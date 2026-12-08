package screentunnel

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestHeaderRoundTripLeavesPayloadUnread(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteHeader(&buf, KindPreview, 3000); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("GET / HTTP/1.1\r\n")
	kind, port, err := ReadHeader(&buf)
	if err != nil || kind != KindPreview || port != 3000 {
		t.Fatalf("ReadHeader = %q %d %v", kind, port, err)
	}
	if rest, _ := io.ReadAll(&buf); string(rest) != "GET / HTTP/1.1\r\n" {
		t.Fatalf("header read consumed payload: %q", rest)
	}

	buf.Reset()
	if err := WriteHeader(&buf, KindEgress, 0); err != nil {
		t.Fatal(err)
	}
	if kind, _, err := ReadHeader(&buf); err != nil || kind != KindEgress {
		t.Fatalf("ReadHeader egress = %q %v", kind, err)
	}
}

func TestHeaderRejectsInvalidStreams(t *testing.T) {
	if err := WriteHeader(io.Discard, KindPreview, 80); err == nil {
		t.Fatal("expected a privileged preview port to be refused")
	}
	if err := WriteHeader(io.Discard, "shell", 0); err == nil {
		t.Fatal("expected an unknown stream kind to be refused")
	}
	for _, header := range []string{
		"preview 80\n",
		"preview 03000\n",
		"preview +3000\n",
		"preview 70000\n",
		"preview 3000 \n",
		"preview\n",
		"Egress\n",
		"shell\n",
		strings.Repeat("a", 64) + "\n",
		"preview 3000", // no terminator
	} {
		if _, _, err := ReadHeader(strings.NewReader(header)); err == nil {
			t.Errorf("ReadHeader(%q) accepted an invalid header", header)
		}
	}
}

func TestSessionsCarryStreamsBothWays(t *testing.T) {
	left, right := net.Pipe()
	client, err := Client(left)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := Server(right)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	done := make(chan string, 1)
	go func() {
		stream, err := client.AcceptStream()
		if err != nil {
			done <- err.Error()
			return
		}
		defer stream.Close()
		kind, port, err := ReadHeader(stream)
		if err != nil {
			done <- err.Error()
			return
		}
		done <- kind + ":" + string(rune('0'+port/1000))
	}()
	stream, err := server.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if err := WriteHeader(stream, KindPreview, 3000); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got != "preview:3" {
			t.Fatalf("unexpected stream header on the other side: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream never arrived")
	}
}

func TestConnListenerDeliversUntilClosed(t *testing.T) {
	ln := NewConnListener()
	a, b := net.Pipe()
	defer b.Close()
	go ln.Deliver(a)
	conn, err := ln.Accept()
	if err != nil || conn != a {
		t.Fatalf("Accept = %v %v", conn, err)
	}
	_ = ln.Close()
	if _, err := ln.Accept(); err == nil {
		t.Fatal("expected Accept to fail after Close")
	}
	c, d := net.Pipe()
	defer d.Close()
	ln.Deliver(c) // must not block or leak after Close
	if _, err := c.Write([]byte("x")); err == nil {
		t.Fatal("a connection delivered after Close must be closed")
	}
}
