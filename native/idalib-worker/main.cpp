#include "json.hpp"
#include "tools.hpp"

#include <arpa/inet.h>
#include <netdb.h>
#include <signal.h>
#include <sys/socket.h>
#include <unistd.h>

#include <cerrno>
#include <chrono>
#include <condition_variable>
#include <cstring>
#include <deque>
#include <iostream>
#include <mutex>
#include <string>
#include <thread>
#include <vector>

namespace {

struct Options {
  std::string host = "127.0.0.1";
  int port = 9399;
  std::string path;
  std::string instance_id;
  std::string ida_dir;
  jig::OpenOptions open_opts;
};

void usage() {
  std::cerr << "usage: jig-idalib --path FILE --instance-id ID [--center-host HOST] [--center-port PORT] [--ida-dir DIR] [--read-only] [--processor PROC] [--file-type TYPE] [--image-base ADDR] [--entry-point ADDR]\n";
}

bool take(int &i, int argc, char **argv, std::string &out) {
  if (i + 1 >= argc) return false;
  out = argv[++i];
  return true;
}

bool parse_args(int argc, char **argv, Options &opt) {
  for (int i = 1; i < argc; ++i) {
    std::string arg = argv[i];
    if (arg == "--center-host") {
      if (!take(i, argc, argv, opt.host)) return false;
    } else if (arg == "--center-port") {
      std::string raw;
      if (!take(i, argc, argv, raw)) return false;
      opt.port = std::stoi(raw);
    } else if (arg == "--path") {
      if (!take(i, argc, argv, opt.path)) return false;
    } else if (arg == "--instance-id") {
      if (!take(i, argc, argv, opt.instance_id)) return false;
    } else if (arg == "--ida-dir") {
      if (!take(i, argc, argv, opt.ida_dir)) return false;
    } else if (arg == "--read-only") {
      opt.open_opts.read_only = true;
    } else if (arg == "--processor") {
      if (!take(i, argc, argv, opt.open_opts.processor)) return false;
    } else if (arg == "--file-type") {
      if (!take(i, argc, argv, opt.open_opts.file_type)) return false;
    } else if (arg == "--image-base") {
      if (!take(i, argc, argv, opt.open_opts.image_base)) return false;
    } else if (arg == "--entry-point") {
      if (!take(i, argc, argv, opt.open_opts.entry_point)) return false;
    } else if (arg == "--auto-analysis" || arg == "--alias" || arg == "--worker-id" || arg == "--ida-arg") {
      if (i + 1 >= argc) return false;
      ++i;
    } else {
      return false;
    }
  }
  return !opt.path.empty() && !opt.instance_id.empty();
}

int connect_host(const std::string &host, int port) {
  addrinfo hints{};
  hints.ai_family = AF_UNSPEC;
  hints.ai_socktype = SOCK_STREAM;
  addrinfo *res = nullptr;
  std::string service = std::to_string(port);
  if (getaddrinfo(host.c_str(), service.c_str(), &hints, &res) != 0) return -1;
  int fd = -1;
  for (addrinfo *it = res; it != nullptr; it = it->ai_next) {
    fd = socket(it->ai_family, it->ai_socktype, it->ai_protocol);
    if (fd < 0) continue;
#ifdef SO_NOSIGPIPE
    int one = 1;
    setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, sizeof(one));
#endif
    if (connect(fd, it->ai_addr, it->ai_addrlen) == 0) break;
    close(fd);
    fd = -1;
  }
  freeaddrinfo(res);
  return fd;
}

bool write_all(int fd, const void *data, size_t n) {
  const char *p = static_cast<const char *>(data);
  while (n > 0) {
    int flags = 0;
#ifdef MSG_NOSIGNAL
    flags |= MSG_NOSIGNAL;
#endif
    ssize_t w = send(fd, p, n, flags);
    if (w < 0) {
      if (errno == EINTR) continue;
      return false;
    }
    p += w;
    n -= static_cast<size_t>(w);
  }
  return true;
}

bool write_message(int fd, const jig::Json &msg) {
  std::string body = jig::dump(msg);
  uint32_t len = htonl(static_cast<uint32_t>(body.size()));
  return write_all(fd, &len, 4) && write_all(fd, body.data(), body.size());
}

bool read_full(int fd, void *data, size_t n) {
  char *p = static_cast<char *>(data);
  while (n > 0) {
    ssize_t r = recv(fd, p, n, 0);
    if (r == 0) return false;
    if (r < 0) {
      if (errno == EINTR) continue;
      return false;
    }
    p += r;
    n -= static_cast<size_t>(r);
  }
  return true;
}

bool read_message(int fd, jig::Json &out, std::string &error) {
  uint32_t len_be = 0;
  if (!read_full(fd, &len_be, 4)) return false;
  uint32_t len = ntohl(len_be);
  if (len == 0 || len > 64 * 1024 * 1024) {
    error = "invalid frame";
    return false;
  }
  std::string body(len, '\0');
  if (!read_full(fd, &body[0], len)) return false;
  try {
    out = jig::parse(body);
  } catch (const std::exception &exc) {
    error = exc.what();
    return false;
  }
  return true;
}

void send_result(int fd, std::mutex &write_mu, const std::string &instance_id, const std::string &id, bool ok, const jig::Json &result, const std::string &error) {
  jig::Json msg = jig::Json::obj();
  msg["type"] = jig::Json::str("tool_result");
  msg["id"] = jig::Json::str(id);
  msg["instanceId"] = jig::Json::str(instance_id);
  jig::Json payload = jig::Json::obj();
  payload["ok"] = jig::Json::boolean(ok);
  payload["result"] = ok ? result : jig::Json::nul();
  payload["error"] = error.empty() ? jig::Json::nul() : jig::Json::str(error);
  msg["payload"] = std::move(payload);
  std::lock_guard<std::mutex> lk(write_mu);
  write_message(fd, msg);
}

struct QueuedCall {
  std::string id;
  std::string tool;
  jig::Json args;
};

}  // namespace

int main(int argc, char **argv) {
  // Never let a broken hub socket kill the worker before close_database() packs the IDB.
  signal(SIGPIPE, SIG_IGN);

  Options opt;
  if (!parse_args(argc, argv, opt)) {
    usage();
    return 2;
  }
  if (!opt.ida_dir.empty()) {
    setenv("IDADIR", opt.ida_dir.c_str(), 1);
  }

  std::string open_error;
  if (!jig::open_database(opt.path, opt.open_opts, open_error)) {
    std::cerr << "[jig-idalib] open_database failed: " << open_error << "\n";
    return 2;
  }

  int fd = connect_host(opt.host, opt.port);
  if (fd < 0) {
    std::cerr << "[jig-idalib] cannot connect to " << opt.host << ":" << opt.port << "\n";
    jig::close_database();
    return 3;
  }

  std::mutex write_mu;
  {
    jig::Json hello = jig::Json::obj();
    hello["type"] = jig::Json::str("hello");
    hello["instanceId"] = jig::Json::str(opt.instance_id);
    hello["payload"] = jig::execute_tool("target.get_metadata", jig::Json::obj(), opt.instance_id, opt.path);
    std::lock_guard<std::mutex> lk(write_mu);
    if (!write_message(fd, hello)) {
      close(fd);
      jig::close_database();
      return 3;
    }
  }
  std::cerr << "[jig-idalib] connected " << opt.host << ":" << opt.port << " as " << opt.instance_id
            << (opt.open_opts.read_only ? " (read-only)" : "") << "\n";

  // Dedicated socket reader thread so "cancel" and "shutdown" frames arrive
  // while the IDA main thread is busy inside decompile/search. All IDA calls
  // remain strictly on the main thread except IDA's THREAD_SAFE set_cancelled().
  std::mutex queue_mu;
  std::condition_variable queue_cv;
  std::deque<QueuedCall> queue;
  bool stop_requested = false;
  std::string active_req_id;

  std::thread reader([&]() {
    while (true) {
      jig::Json msg;
      std::string error;
      if (!read_message(fd, msg, error)) {
        std::lock_guard<std::mutex> lk(queue_mu);
        stop_requested = true;
        if (!active_req_id.empty()) jig::request_cancel();
        queue_cv.notify_all();
        break;
      }
      std::string type = msg.str_or("type");
      if (type == "shutdown") {
        std::lock_guard<std::mutex> lk(queue_mu);
        stop_requested = true;
        if (!active_req_id.empty()) jig::request_cancel();
        queue_cv.notify_all();
        break;
      }
      if (type == "cancel") {
        std::string target_id = msg.str_or("id");
        std::lock_guard<std::mutex> lk(queue_mu);
        if (!active_req_id.empty() && (target_id.empty() || target_id == active_req_id)) {
          jig::request_cancel();
        } else if (!target_id.empty()) {
          for (auto it = queue.begin(); it != queue.end();) {
            if (it->id == target_id) it = queue.erase(it);
            else ++it;
          }
        }
        continue;
      }
      if (type != "tool_call") continue;
      QueuedCall call;
      call.id = msg.str_or("id");
      call.args = jig::Json::obj();
      if (const jig::Json *payload = msg.find("payload"); payload != nullptr) {
        call.tool = payload->str_or("tool");
        if (const jig::Json *raw = payload->find("arguments"); raw != nullptr) call.args = *raw;
      }
      {
        std::lock_guard<std::mutex> lk(queue_mu);
        queue.push_back(std::move(call));
      }
      queue_cv.notify_one();
    }
  });

  bool stop = false;
  while (!stop) {
    QueuedCall call;
    bool has_call = false;
    {
      std::unique_lock<std::mutex> lk(queue_mu);
      queue_cv.wait_for(lk, std::chrono::milliseconds(50), [&]() {
        return stop_requested || !queue.empty();
      });
      if (stop_requested) break;
      if (!queue.empty()) {
        call = std::move(queue.front());
        queue.pop_front();
        active_req_id = call.id;
        has_call = true;
      }
    }
    if (!has_call) {
      jig::pump_auto_steps(8);
      continue;
    }

    jig::clear_cancel();
    try {
      jig::Json result = jig::execute_tool(call.tool, call.args, opt.instance_id, opt.path);
      if (const jig::Json *exit_flag = result.find("exit"); exit_flag != nullptr && exit_flag->type == jig::Json::BOOL && exit_flag->b) {
        stop = true;
      }
      send_result(fd, write_mu, opt.instance_id, call.id, true, result, "");
    } catch (const std::exception &exc) {
      send_result(fd, write_mu, opt.instance_id, call.id, false, jig::Json::nul(), exc.what());
    }
    jig::clear_cancel();
    {
      std::lock_guard<std::mutex> lk(queue_mu);
      active_req_id.clear();
    }
  }

  shutdown(fd, SHUT_RDWR);
  close(fd);
  if (reader.joinable()) reader.join();
  jig::close_database();
  return 0;
}
