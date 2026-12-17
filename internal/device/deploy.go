package device

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/Foxhind/macdroidfs/internal/adb"
	"github.com/Foxhind/macdroidfs/internal/agentbin"
	"github.com/Foxhind/macdroidfs/internal/proto"
)

const remoteDir = "/data/local/tmp"

const legacyProbe = `if abi=$(getprop ro.product.cpu.abi 2>/dev/null) && [ -n "$abi" ]; then
    printf 'android %s /sdcard\n' "$abi"
else
    printf 'linux '; uname -m
    if [ -d /sdcard ]; then printf '/sdcard\n'; else printf '/\n'; fi
    if [ -r /proc/device-tree/model ]; then tr -d '\000' < /proc/device-tree/model; fi
fi`

// ADBDialer starts the agent on a device through adb, installing it first
// when it is missing or outdated.
type ADBDialer struct {
	ADB    *adb.Client
	Serial string

	mu     sync.Mutex
	target deployment
}

type deployment struct {
	remote, root, model string
	bin                 []byte
	legacy              bool
}

// NewADBBackend creates a backend that can launch its agent over either ADB
// command service. An empty root lets the device choose the default export.
func NewADBBackend(client *adb.Client, serial, root string, opt Options) *Backend {
	dialer := &ADBDialer{ADB: client, Serial: serial}
	b := NewBackend(dialer.Dial, root, opt)
	b.deviceDetails = dialer.details
	return b
}

func abiToArch(abi string) string {
	switch {
	case strings.HasPrefix(abi, "arm64"):
		return "arm64"
	case strings.HasPrefix(abi, "armeabi"):
		return "arm"
	case abi == "x86_64":
		return "amd64"
	case abi == "x86":
		return "386"
	}
	return ""
}

func legacyArch(machine string) string {
	switch machine {
	case "aarch64", "arm64":
		return "arm64"
	case "armv7l", "armv8l":
		return "arm"
	case "x86_64":
		return "amd64"
	case "i386", "i486", "i586", "i686":
		return "386"
	}
	return ""
}

func (d *ADBDialer) details() (root, model string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.target.root, d.target.model
}

func (d *ADBDialer) resolve(ctx context.Context) (deployment, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.target.remote != "" {
		return d.target, nil
	}
	target := deployment{root: "/sdcard"}
	out, err := d.ADB.Exec(ctx, d.Serial, "getprop ro.product.cpu.abi", 10*time.Second)
	arch := abiToArch(strings.TrimSpace(out))
	if err != nil || arch == "" {
		if err == nil {
			err = fmt.Errorf("unsupported device ABI %q", strings.TrimSpace(out))
		}
		if ctx.Err() != nil {
			return deployment{}, ctx.Err()
		}
		legacy, lerr := d.ADB.Shell(ctx, d.Serial, legacyProbe, 10*time.Second)
		if lerr != nil {
			return deployment{}, fmt.Errorf("query device ABI: %w (legacy shell: %w)", err, lerr)
		}
		fields := strings.Fields(legacy)
		if len(fields) < 3 || (fields[2] != "/sdcard" && fields[2] != "/") {
			return deployment{}, fmt.Errorf("query device ABI: %w (unexpected legacy shell response %q)", err, legacy)
		}
		arch = ""
		switch fields[0] {
		case "android":
			arch = abiToArch(fields[1])
		case "linux":
			arch = legacyArch(fields[1])
			board := strings.Join(fields[3:], " ")
			if board == "Yandex Plum" || strings.HasPrefix(board, "Yandex Plum ") {
				target.model = "Яндекс Станция Лайт 2"
			}
		}
		if arch == "" {
			return deployment{}, fmt.Errorf("query device ABI: %w (unsupported legacy architecture %q)", err, fields[1])
		}
		target.legacy, target.root = true, fields[2]
	}
	bin, err := agentbin.Get(arch)
	if err != nil {
		return deployment{}, err
	}
	sum := sha256.Sum256(bin)
	target.remote = remoteDir + "/macdroidfs-agent-" + hex.EncodeToString(sum[:6])
	target.bin = bin
	d.target = target
	return target, nil
}

// launch starts the agent and verifies its banner.
func (d *ADBDialer) launch(ctx context.Context, target deployment) (net.Conn, error) {
	service := "exec:" + target.remote
	if target.legacy {
		// The legacy shell opens a PTY. Switch it to raw mode before any
		// agent frames so line discipline and echo cannot corrupt them.
		service = "shell:stty raw -echo </dev/tty && exec " + target.remote
	}
	conn, err := d.ADB.Open(ctx, d.Serial, service)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	buf := make([]byte, len(proto.Banner))
	n, err := io.ReadFull(conn, buf)
	if err != nil || string(buf) != proto.Banner {
		// Usually a shell error such as "not found"; grab the rest of it.
		rest := make([]byte, 256)
		conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		m, _ := conn.Read(rest)
		conn.Close()
		msg := strings.TrimSpace(string(buf[:n]) + string(rest[:m]))
		if msg == "" && err != nil {
			msg = err.Error()
		}
		return nil, fmt.Errorf("agent did not start: %s", msg)
	}
	if !stop() {
		conn.Close()
		return nil, ctx.Err()
	}
	conn.SetReadDeadline(time.Time{})
	return conn, nil
}

// Dial starts the agent on the device, reinstalling it if it is missing or
// stale, and returns its stream with the banner already consumed.
func (d *ADBDialer) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	target, err := d.resolve(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := d.launch(ctx, target)
	if err == nil {
		return conn, nil
	}
	if ctx.Err() != nil {
		return nil, err
	}
	// Missing or stale: (re)install and try once more.
	if !target.legacy {
		d.ADB.Exec(ctx, d.Serial, "rm -f "+remoteDir+"/macdroidfs-agent-*", 10*time.Second)
	}
	if perr := d.ADB.Push(ctx, d.Serial, target.remote, 0o100755, target.bin); perr != nil {
		return nil, fmt.Errorf("install agent: %w (first attempt: %w)", perr, err)
	}
	return d.launch(ctx, target)
}
