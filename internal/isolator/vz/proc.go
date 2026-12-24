package vz

import (
	"bytes"
	"encoding/binary"
	"strings"
)

// parseDarwinProcArgs2 extracts the space-joined argv entries from a Darwin
// `KERN_PROCARGS2` sysctl buffer (`int32 argc`, `exec_path`, zero padding,
// `argc` null-terminated arguments, then environment strings).
func parseDarwinProcArgs2(raw []byte) string {
	if len(raw) < 4 {
		return ""
	}
	argc := int(int32(binary.LittleEndian.Uint32(raw[:4])))
	if argc <= 0 {
		return ""
	}
	rest := raw[4:]
	execEnd := bytes.IndexByte(rest, 0)
	if execEnd < 0 {
		return ""
	}
	rest = rest[execEnd:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	args := make([]string, 0, min(argc, 16))
	for len(args) < argc && len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			args = append(args, string(rest))
			break
		}
		args = append(args, string(rest[:end]))
		rest = rest[end+1:]
	}
	return strings.Join(args, " ")
}
