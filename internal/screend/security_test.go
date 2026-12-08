package screend

import (
	"bytes"
	"encoding/binary"
	"net"
	"strconv"
	"testing"
)

func TestFilterRFBClientStreamRefusesDowngradeAndOtherSecurityTypes(t *testing.T) {
	cases := map[string][]byte{
		// RFB 3.3 has no client security-type byte: the next byte would be
		// read as ClientInit and desynchronize the filter.
		"rfb 3.3":      append([]byte("RFB 003.003\n"), 1, 4, 1, 0, 0, 0, 0, 0, 'a'),
		"rfb 3.7":      append([]byte("RFB 003.007\n"), 1, 1),
		"vnc auth":     append([]byte("RFB 003.008\n"), 2, 1),
		"garbage":      []byte("GET / HTTP/1.1\r\n"),
		"short header": []byte("RFB 003"),
	}
	for name, stream := range cases {
		var out bytes.Buffer
		if err := FilterRFBClientStream(bytes.NewReader(stream), &out, true); err == nil {
			t.Errorf("%s: expected the view filter to fail closed", name)
		}
		if bytes.Contains(out.Bytes(), []byte{rfbMsgKeyEvent, 1}) {
			t.Errorf("%s: input event leaked through the filter", name)
		}
	}
}

func TestFilterRFBClientStreamForcesSharedSession(t *testing.T) {
	stream := append([]byte("RFB 003.008\n"), 1, 0) // ClientInit shared=0
	var out bytes.Buffer
	if err := FilterRFBClientStream(bytes.NewReader(stream), &out, true); err != nil {
		t.Fatal(err)
	}
	if got := out.Bytes()[len(out.Bytes())-1]; got != 1 {
		t.Fatalf("expected a viewer's ClientInit forced to shared, got %d", got)
	}
}

func TestFilterRFBClientStreamStripsUnframedEncodings(t *testing.T) {
	encodings := []int32{
		7,           // Tight: kept
		-239,        // Cursor: kept
		-313,        // ContinuousUpdates: stripped
		-312,        // Fence: stripped
		-258,        // QEMU extended key event: stripped
		-259,        // QEMU audio: stripped
		-0x3f5e1a32, // extended clipboard (0xc0a1e5ce): stripped
		-224,        // LastRect: kept
	}
	msg := make([]byte, 4+4*len(encodings))
	msg[0] = rfbMsgSetEncodings
	binary.BigEndian.PutUint16(msg[2:4], uint16(len(encodings)))
	for i, enc := range encodings {
		binary.BigEndian.PutUint32(msg[4+4*i:], uint32(enc))
	}
	stream := append(append([]byte("RFB 003.008\n"), 1, 1), msg...)
	var out bytes.Buffer
	if err := FilterRFBClientStream(bytes.NewReader(stream), &out, true); err != nil {
		t.Fatal(err)
	}
	got := out.Bytes()[14:]
	if got[0] != rfbMsgSetEncodings {
		t.Fatalf("expected SetEncodings forwarded, got %x", got)
	}
	count := int(binary.BigEndian.Uint16(got[2:4]))
	var kept []int32
	for i := range count {
		kept = append(kept, int32(binary.BigEndian.Uint32(got[4+4*i:])))
	}
	want := []int32{7, -239, -224}
	if len(kept) != len(want) || len(got) != 4+4*count {
		t.Fatalf("kept encodings %v, want %v (message %x)", kept, want, got)
	}
	for i := range want {
		if kept[i] != want[i] {
			t.Fatalf("kept encodings %v, want %v", kept, want)
		}
	}
}

func TestFilterRFBClientStreamRejectsNegativeCutTextLength(t *testing.T) {
	cut := make([]byte, 8)
	cut[0] = rfbMsgClientCutText
	binary.BigEndian.PutUint32(cut[4:8], uint32(0xfffffff0))
	stream := append(append([]byte("RFB 003.008\n"), 1, 1), cut...)
	if err := FilterRFBClientStream(bytes.NewReader(stream), &bytes.Buffer{}, true); err == nil {
		t.Fatal("expected an extended-clipboard (negative length) message to fail closed")
	}
}

func freeLoopbackPort(t *testing.T) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := uint16(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()
	return port
}

func TestValidateNavigationPolicy(t *testing.T) {
	public, err := NewServer(ServerConfig{TempDir: t.TempDir(), EgressMode: "public"})
	if err != nil {
		t.Fatal(err)
	}
	defer public.forwarder.Close()
	capsuleOnly, err := NewServer(ServerConfig{TempDir: t.TempDir(), EgressMode: "capsule_only"})
	if err != nil {
		t.Fatal(err)
	}
	defer capsuleOnly.forwarder.Close()

	// A forwarded preview port needs a stream opener; it is never dialed here.
	public.forwarder.open = func() (net.Conn, error) { return nil, net.ErrClosed }
	capsuleOnly.forwarder.open = public.forwarder.open
	preview := freeLoopbackPort(t)
	if err := public.forwarder.SyncPorts([]uint16{preview, cdpPort, egressProxyPort, 7777, 22}); err != nil {
		t.Fatalf("sync ports: %v", err)
	}
	if got := public.forwarder.Ports(); len(got) != 1 || got[0] != preview {
		t.Fatalf("expected only the preview port forwarded, got %v", got)
	}
	capsulePreview := freeLoopbackPort(t)
	if err := capsuleOnly.forwarder.SyncPorts([]uint16{capsulePreview}); err != nil {
		t.Fatal(err)
	}

	previewURL := "http://127.0.0.1:" + itoa(preview) + "/app"
	allowedPublic := []string{"https://example.com/", "http://example.com:8443/x", previewURL,
		"http://localhost:" + itoa(preview) + "/"}
	for _, raw := range allowedPublic {
		if err := public.validateNavigation(raw); err != nil {
			t.Errorf("public screen refused %q: %v", raw, err)
		}
	}
	refusedPublic := []string{
		"file:///etc/passwd",
		"javascript:alert(1)",
		"chrome://settings",
		"http://user:pw@example.com/",
		"http://127.0.0.1:9222/json/version",
		"http://localhost:3128/",
		"http://127.0.0.1:7777/",
		"http://127.1:9222/",
		"http://2130706433:9222/",
		"http://[::1]:9222/",
		"http://0.0.0.0:9222/",
		"http://devtools.localhost:9222/",
		"http://127.0.0.1/",
		"http://127.0.0.1:" + itoa(freeLoopbackPort(t)) + "/", // not forwarded
	}
	for _, raw := range refusedPublic {
		if err := public.validateNavigation(raw); err == nil {
			t.Errorf("public screen allowed %q", raw)
		}
	}

	if err := capsuleOnly.validateNavigation("http://127.0.0.1:" + itoa(capsulePreview) + "/"); err != nil {
		t.Errorf("capsule_only screen refused its own preview: %v", err)
	}
	for _, raw := range []string{"https://example.com/", "http://10.0.0.1/", "http://169.254.169.254/"} {
		if err := capsuleOnly.validateNavigation(raw); err == nil {
			t.Errorf("capsule_only screen allowed %q", raw)
		}
	}
}

func TestNormalizeEgressModeFailsClosed(t *testing.T) {
	for in, want := range map[string]string{"": "public", "public": "public", "capsule_only": "capsule_only"} {
		if got, err := NormalizeEgressMode(in); err != nil || got != want {
			t.Errorf("NormalizeEgressMode(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"Public", "open", "none", "capsule-only"} {
		if _, err := NormalizeEgressMode(in); err == nil {
			t.Errorf("NormalizeEgressMode(%q) accepted an unknown mode", in)
		}
	}
}

func TestResolveKey(t *testing.T) {
	for _, name := range []string{"Enter", "enter", "Tab", "Escape", "Backspace", "ArrowDown", "a", "Z", "1", "é"} {
		if _, err := resolveKey(name); err != nil {
			t.Errorf("resolveKey(%q): %v", name, err)
		}
	}
	for _, name := range []string{"", "NotAKey", "ab", "Control+Alt+Delete"} {
		if _, err := resolveKey(name); err == nil {
			t.Errorf("resolveKey(%q) accepted an unsupported key", name)
		}
	}
}

func itoa(port uint16) string { return strconv.Itoa(int(port)) }
