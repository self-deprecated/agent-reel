//go:build linux

package reel

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const liveBytesUpgrade = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nSec-Websocket-Accept: fixed\r\nSec-Websocket-Protocol: v1.alis\r\nUpgrade: websocket\r\n\r\n"

func liveBytesFrames() []byte {
	return bytes.Repeat([]byte("\x82\x7e\x04\x00"+strings.Repeat("live terminal ", 73)+"xx"), 1024)
}

// liveBytesRecorder is a stand-in recorder process: it answers any request
// with a fixed upgrade, the request it was sent and 1 MB of frames.
func liveBytesRecorder() {
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		panic(e)
	}
	fmt.Println("listening")
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); os.Exit(0) }()
	for {
		c, e := l.Accept()
		if e != nil {
			panic(e)
		}
		head := ""
		for in := bufio.NewReader(c); !strings.HasSuffix(head, "\r\n\r\n"); {
			line, e := in.ReadString('\n')
			if head += line; e != nil {
				break
			}
		}
		_, _ = io.WriteString(c, liveBytesUpgrade+head)
		_, _ = c.Write(liveBytesFrames())
		_ = c.Close()
	}
}

// The live pages, the refused and the upgraded live route: the raw bytes on
// the wire are the same whether or not the client accepts gzip.
func TestLibraryLiveBytesIgnoreAcceptEncoding(t *testing.T) {
	if os.Getenv("AREEL_LIVE_BYTES_RECORDER") != "" {
		liveBytesRecorder()
	}
	recorder := exec.Command(os.Args[0], "-test.run=^TestLibraryLiveBytesIgnoreAcceptEncoding$")
	recorder.Env = append(os.Environ(), "AREEL_LIVE_BYTES_RECORDER=1")
	stdin, e := recorder.StdinPipe()
	if e != nil {
		t.Fatal(e)
	}
	stdout, e := recorder.StdoutPipe()
	if e != nil {
		t.Fatal(e)
	}
	if e := recorder.Start(); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = recorder.Wait() })
	if line, e := bufio.NewReader(stdout).ReadString('\n'); line != "listening\n" {
		t.Fatal(line, e)
	}
	process, e := identify(recorder.Process.Pid)
	if e != nil {
		t.Fatal(e)
	}
	socket, e := discoverRecorderSocket(process)
	if e != nil {
		t.Fatal(e)
	}
	g := newVisualGUI(t, "recording")
	g.begin(1, 80, 24)
	g.view(0, visualGUIText("LIVE-SCREEN"))
	g.commit(1)
	g.state.Segments[0].Live = &LiveCapability{Version: 1, Recording: g.id, Segment: 1, Socket: socket}
	g.saveState()
	if e := libraryLiveValidate(context.Background(), g.root, g.id, 1); e != nil {
		t.Fatal(e)
	}
	server := httptest.NewUnstartedServer(g.h)
	address := server.Listener.Addr().String()
	if g.h.access, e = newLibraryAccess(address, libraryAccessConfig{}); e != nil {
		t.Fatal(e)
	}
	server.Start()
	defer server.Close()
	exchange := func(path, extra string) []byte {
		c, e := net.Dial("tcp4", address)
		if e != nil {
			t.Fatal(e)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(30 * time.Second))
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\n%s\r\n", path, address, extra)
		raw, e := io.ReadAll(c)
		if e != nil {
			// A refusal is a whole response on a connection that stays open.
			t.Fatalf("%s: %v after %d bytes: %.300q", path, e, len(raw), raw)
		}
		head, body, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
		if i := bytes.Index(head, []byte("\r\nDate: ")); i >= 0 {
			head = append(head[:i:i], head[i+len("\r\nDate: Mon, 02 Jan 2006 15:04:05 GMT"):]...)
		}
		return append(append(head, "\r\n\r\n"...), body...)
	}
	const plainly = "Connection: close\r\n"
	const websocket = "Connection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Protocol: v1.alis\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==\r\n"
	live := "/api/recordings/" + g.id + "/segments/1/live"
	for _, c := range []struct{ name, path, extra, want string }{
		{"viewer", "/recordings/" + g.id + "?mode=live", plainly, `data-mode="live"`},
		{"default-viewer", "/recordings/" + g.id, plainly, `data-mode="live"`},
		{"player", "/player/" + g.id + "?mode=live&segment=1", plainly, live},
		{"still", "/player/" + g.id + "?mode=live&segment=1&still=1", plainly, "/preview-durable"},
		{"screen", "/api/recordings/" + g.id + "/preview-durable", plainly, "LIVE-SCREEN"},
		{"no-upgrade", live, plainly, "400 Bad Request"},
		{"websocket", live, websocket, "\r\n\r\nGET /ws HTTP/1.1\r\n"},
	} {
		var plain, coded []byte
		// The pages show the elapsed time, which may tick between the two. The
		// live stream has no such excuse: one difference is a failure.
		for range 20 {
			plain, coded = exchange(c.path, c.extra), exchange(c.path, c.extra+"Accept-Encoding: gzip, deflate, br\r\n")
			if bytes.Equal(plain, coded) || c.name == "websocket" {
				break
			}
		}
		if !bytes.Equal(plain, coded) || !bytes.Contains(plain, []byte(c.want)) || bytes.Contains(plain, []byte("\r\nVary:")) || bytes.Contains(plain, []byte("\r\nContent-Encoding:")) {
			t.Errorf("%s: %d and %d bytes: %.300q", c.name, len(plain), len(coded), coded)
		}
		if c.name == "websocket" && !bytes.HasSuffix(plain, liveBytesFrames()) {
			t.Errorf("websocket: frames changed on the way, %d bytes", len(plain))
		}
	}
}
