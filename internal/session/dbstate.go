package session

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	btreeDirtyOffset = 18
	btreeSigOffset   = 19
	btreeHeaderSize  = 28
)

var (
	btreeSignature   = []byte("B-tree v2")
	unpackedSuffixes = []string{".id0", ".id1", ".id2", ".nam", ".til"}
	probeMu          sync.Mutex
)

// DatabaseFileState classifies the on-disk state of an IDA database without opening IDA.
type DatabaseFileState string

const (
	DBStateMissing  DatabaseFileState = "missing"
	DBStatePacked   DatabaseFileState = "packed"
	DBStateInUse    DatabaseFileState = "in_use"
	DBStateCrashed  DatabaseFileState = "crashed"
	DBStateUnpacked DatabaseFileState = "unpacked"
	DBStateUnknown  DatabaseFileState = "unknown"
)

// DatabaseProbe summarizes the on-disk packed and unpacked components of a target.
type DatabaseProbe struct {
	State         DatabaseFileState
	RequestedPath string
	IDBPath       string
	ID0Path       string
	PackedExists  bool
	UnpackedFiles []string
	Dirty         *bool
	Error         string
}

// ExpectedIDBPath returns the packed .i64/.idb path associated with path.
func ExpectedIDBPath(path string) string {
	clean := filepath.Clean(path)
	ext := strings.ToLower(filepath.Ext(clean))
	switch ext {
	case ".i64", ".idb":
		return clean
	case ".id0", ".id1", ".id2", ".nam", ".til":
		base := strings.TrimSuffix(clean, filepath.Ext(clean))
		if _, err := os.Stat(base + ".idb"); err == nil {
			return base + ".idb"
		}
		return base + ".i64"
	default:
		if _, err := os.Stat(clean + ".idb"); err == nil {
			return clean + ".idb"
		}
		return clean + ".i64"
	}
}

func unpackedPaths(idbPath string) []string {
	ext := filepath.Ext(idbPath)
	base := strings.TrimSuffix(idbPath, ext)
	out := make([]string, 0, len(unpackedSuffixes))
	for _, suf := range unpackedSuffixes {
		out = append(out, base+suf)
	}
	return out
}

// ProbeDatabaseState inspects .id0 OS locking and the B-tree isTreeOpen flag.
// Probes are serialized in-process so concurrent calls never see each other's lock.
func ProbeDatabaseState(path string) DatabaseProbe {
	idb := ExpectedIDBPath(path)
	candidates := unpackedPaths(idb)
	id0 := candidates[0]

	var unpacked []string
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			unpacked = append(unpacked, p)
		}
	}
	packedExists := false
	if st, err := os.Stat(idb); err == nil && !st.IsDir() {
		packedExists = true
	}

	res := DatabaseProbe{
		RequestedPath: filepath.Clean(path),
		IDBPath:       idb,
		ID0Path:       id0,
		PackedExists:  packedExists,
		UnpackedFiles: unpacked,
	}

	if len(unpacked) == 0 {
		if packedExists {
			res.State = DBStatePacked
		} else {
			res.State = DBStateMissing
		}
		return res
	}

	if _, err := os.Stat(id0); err != nil {
		res.State = DBStateUnknown
		res.Error = "发现不完整的解包数据库文件（缺少 .id0）"
		return res
	}

	probeMu.Lock()
	defer probeMu.Unlock()

	locked, hdr, err := probeID0Header(id0)
	if err != nil {
		res.State = DBStateUnknown
		res.Error = err.Error()
		return res
	}
	if locked {
		res.State = DBStateInUse
		return res
	}
	if len(hdr) < btreeHeaderSize || !bytes.Equal(hdr[btreeSigOffset:btreeHeaderSize], btreeSignature) {
		res.State = DBStateUnknown
		res.Error = ".id0 文件头无法识别（非 B-tree v2）"
		return res
	}
	dirty := hdr[btreeDirtyOffset] != 0
	res.Dirty = &dirty
	if dirty {
		res.State = DBStateCrashed
	} else {
		res.State = DBStateUnpacked
	}
	return res
}

func probeID0Header(id0 string) (locked bool, hdr []byte, err error) {
	f, err := os.OpenFile(id0, os.O_RDONLY, 0)
	if err != nil {
		return false, nil, err
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return true, nil, nil
		}
		return false, nil, err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()

	buf := make([]byte, btreeHeaderSize)
	n, rerr := io.ReadFull(f, buf)
	if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
		return false, nil, rerr
	}
	return false, buf[:n], nil
}

// PrepareDatabaseForOpen checks for foreign IDA locks and backs up crashed
// unpacked leftovers when a packed .i64/.idb base is available.
func PrepareDatabaseForOpen(path string) (recovery string, backupDir string, err error) {
	probe := ProbeDatabaseState(path)
	switch probe.State {
	case DBStateInUse:
		return "", "", fmt.Errorf("数据库正被其他 IDA 进程占用（.id0 已锁定）: %s", filepath.Base(probe.ID0Path))
	case DBStateCrashed:
		// If the user explicitly asked to open .id0 directly, let IDA repair it in place.
		if strings.EqualFold(filepath.Ext(path), ".id0") || !probe.PackedExists {
			return "repaired", "", nil
		}
		dir, berr := backupCrashedUnpacked(probe)
		if berr != nil {
			return "", "", fmt.Errorf("备份崩溃残留文件失败: %w", berr)
		}
		return "restored", dir, nil
	default:
		return "none", "", nil
	}
}

func backupCrashedUnpacked(probe DatabaseProbe) (string, error) {
	probeMu.Lock()
	defer probeMu.Unlock()

	// Re-acquire .id0 lock while moving sibling components so we never race a live IDA.
	f, err := os.OpenFile(probe.ID0Path, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return "", fmt.Errorf("数据库已被其他 IDA 进程打开")
		}
		return "", err
	}

	stamp := time.Now().UTC().Format("20060102-150405")
	backupDir := fmt.Sprintf("%s.crash-%s", probe.IDBPath, stamp)
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return "", err
	}

	// Copy every unpacked file into backupDir first (durability before unlink).
	for _, src := range probe.UnpackedFiles {
		dst := filepath.Join(backupDir, filepath.Base(src))
		if err := copyFile(src, dst); err != nil {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
			return "", err
		}
	}

	// Remove non-.id0 files first, keeping the lock-bearing .id0 last.
	for _, src := range probe.UnpackedFiles {
		if filepath.Clean(src) == filepath.Clean(probe.ID0Path) {
			continue
		}
		if err := os.Remove(src); err != nil && !os.IsNotExist(err) {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
			return "", err
		}
	}
	err = os.Remove(probe.ID0Path)
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	return backupDir, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
