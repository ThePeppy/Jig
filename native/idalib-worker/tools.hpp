#pragma once

#include "json.hpp"

#include <string>

namespace jig {

struct OpenOptions {
  bool read_only = false;
  std::string processor;
  std::string file_type;
  std::string image_base;
  std::string entry_point;
};

bool open_database(const std::string &path, const OpenOptions &opts, std::string &error);
void close_database();
Json execute_tool(const std::string &name, const Json &args, const std::string &instance_id, const std::string &input_path);
int pump_auto_steps(int max_steps);

// Thread-safe cooperative cancellation bridge to IDA's ui_set_cancelled / ui_clr_cancelled.
void request_cancel();
void clear_cancel();

}  // namespace jig
