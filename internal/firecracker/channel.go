//go:build linux

package firecracker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"
)

const (
	guestPort = 1024
	maxLine   = 64 << 10
)

// message is anything the guest sends. After start, a job can forge all of it.
type message struct {
	Type     string `json:"type"`
	Contract int    `json:"contract"`
	Image    string `json:"image_version"`
	Data     string `json:"data"`
	Message  string `json:"message"`
	ExitCode int    `json:"exit_code"`
	// Features are the additions to the contract that the guest supports.
	Features []string `json:"features"`
	Cache    struct {
		State string `json:"state"`
		Clean bool   `json:"clean"`
	} `json:"cache"`
}

// request is the one message to the guest.
type request struct {
	Type      string `json:"type"`
	JITConfig string `json:"jit_config,omitempty"`
	Script    string `json:"script,omitempty"`
	LateCache bool   `json:"late_cache,omitempty"`
	// Runner names the disk whose runner replaces the image's.
	Runner *runnerDisk `json:"runner,omitempty"`
}

type runnerDisk struct {
	Device string `json:"device"`
	Size   int64  `json:"size"`
}

// channel is one connection to the guest.
type channel struct {
	net.Conn
	r *bufio.Reader
}

// dial opens the control channel once.
func dial(ctx context.Context, dir string) (*channel, error) {
	// A socket's path may have only 107 characters; the folder's may be longer.
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", fmt.Sprintf("/proc/self/fd/%d/v.sock", f.Fd()))
	if err != nil {
		return nil, err
	}
	c := &channel{conn, bufio.NewReaderSize(conn, maxLine)}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	_, err = fmt.Fprintf(conn, "CONNECT %d\n", guestPort)
	var line []byte
	if err == nil {
		line, err = c.r.ReadSlice('\n')
	}
	if err == nil && !strings.HasPrefix(string(line), "OK ") {
		err = errors.New("unexpected answer to CONNECT")
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return c, nil
}

// connect retries until the guest listens or ctx ends.
func connect(ctx context.Context, dir string) (*channel, error) {
	for {
		c, err := dial(ctx, dir)
		if err == nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the VM does not answer: %w", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// next reads one message, until ctx ends. A line that is too long or not JSON is
// an error: the guest agent never sends one.
func (c *channel) next(ctx context.Context) (message, error) {
	stop := context.AfterFunc(ctx, func() { _ = c.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()
	line, err := c.r.ReadSlice('\n')
	if err != nil {
		if ctx.Err() != nil {
			return message{}, ctx.Err()
		}
		return message{}, err
	}
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		return message{}, errors.New("the VM sent something that is not a message")
	}
	return m, nil
}

func (c *channel) send(r any) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err = c.Write(append(raw, '\n'))
	return err
}

// expect reads until a message of the wanted type. onLog gets script output.
func (c *channel) expect(ctx context.Context, want string, onLog func(string)) (message, error) {
	for {
		m, err := c.next(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("the connection to the VM ended")
			}
			return m, fmt.Errorf("waiting for %q: %w", want, err)
		}
		switch m.Type {
		case want:
			return m, nil
		case "error":
			return m, fmt.Errorf("the VM reports: %.500q", m.Message)
		case "log":
			if onLog != nil {
				onLog(m.Data)
			}
		}
	}
}
