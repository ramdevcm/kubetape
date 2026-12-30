//go:build linux

package main

// socket_resolver.go — recovers a connection's IPv4 tuple without eBPF address
// capture. The agent runs with hostPID, so /proc/<tgid>/ is the target
// process's view: /proc/<tgid>/fd/<fd> resolves to socket:[inode], and
// /proc/<tgid>/net/tcp{,6} (the process's netns = the pod's netns) lists that
// inode's local + remote address. local_address is therefore the pod's own IP
// and rem_address the peer's — both feed ResolveIP for src/dst pod resolution.
//
// Best-effort: very short-lived sockets may already be closed by the time
// userspace looks; callers fall back to Host-header enrichment when this misses.

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
)

// procRoot is the host /proc. When the agent mounts the host's /proc at
// /hostproc (KUBETAPE_PROC), we read there; otherwise the container /proc, which
// is already the host's when hostPID is set.
var procRoot = func() string {
	if p := os.Getenv("KUBETAPE_PROC"); p != "" {
		return p
	}
	return "/proc"
}()

type sockTuple struct {
	localIP   string
	localPort int
	remIP     string
	remPort   int
}

// procPermOnce limits the /proc permission message to one log line.
var procPermOnce sync.Once

// resolveSocket returns the tuple for (tgid, fd), ok=false if not found.
func resolveSocket(tgid uint32, fd int32) (sockTuple, bool) {
	link, err := os.Readlink(fmt.Sprintf("%s/%d/fd/%d", procRoot, tgid, fd))
	if err != nil {
		if isPermErr(err) {
			procPermOnce.Do(func() {
				log.Printf("reading %s/%d/fd/%d failed: %v%s", procRoot, tgid, fd, err, permissionHint("proc", err))
			})
		}
		return sockTuple{}, false
	}
	if !strings.HasPrefix(link, "socket:[") {
		return sockTuple{}, false
	}
	inode := strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")

	for _, base := range []string{"tcp", "tcp6"} {
		if t, ok := scanProcNet(fmt.Sprintf("%s/%d/net/%s", procRoot, tgid, base), inode); ok {
			return t, true
		}
	}
	return sockTuple{}, false
}

// scanProcNet finds the row whose inode column matches and decodes its
// local/remote hex addresses.
func scanProcNet(path, inode string) (sockTuple, bool) {
	f, err := os.Open(path)
	if err != nil {
		return sockTuple{}, false
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	first := true
	for sc.Scan() {
		if first { // header
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		// 0:sl 1:local 2:rem 3:st ... 9:inode
		if len(fields) < 10 || fields[9] != inode {
			continue
		}
		lip, lport := parseHexAddr(fields[1])
		rip, rport := parseHexAddr(fields[2])
		if lip == "" {
			return sockTuple{}, false
		}
		return sockTuple{localIP: lip, localPort: lport, remIP: rip, remPort: rport}, true
	}
	return sockTuple{}, false
}

// parseHexAddr decodes "0100007F:1F90" (little-endian IPv4 hex : port hex) and
// the 32-hex-nibble IPv6 form into a dotted/colon string + port.
func parseHexAddr(s string) (string, int) {
	parts := strings.SplitN(s, ":", 2)
	if len(parts) != 2 {
		return "", 0
	}
	port64, err := strconv.ParseUint(parts[1], 16, 32)
	if err != nil {
		return "", 0
	}
	raw, err := hexToBytes(parts[0])
	if err != nil {
		return "", 0
	}
	switch len(raw) {
	case 4: // IPv4, little-endian
		ip := net.IPv4(raw[3], raw[2], raw[1], raw[0])
		return ip.String(), int(port64)
	case 16: // IPv6, per-word little-endian
		b := make([]byte, 16)
		for i := 0; i < 16; i += 4 {
			binary.LittleEndian.PutUint32(b[i:i+4], binary.BigEndian.Uint32(raw[i:i+4]))
		}
		return net.IP(b).String(), int(port64)
	}
	return "", 0
}

func hexToBytes(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("odd hex len")
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		v, err := strconv.ParseUint(s[i*2:i*2+2], 16, 8)
		if err != nil {
			return nil, err
		}
		out[i] = byte(v)
	}
	return out, nil
}
