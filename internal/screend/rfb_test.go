package screend

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

type chunkedReader struct {
	data      []byte
	chunkSize int
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if len(c.data) == 0 {
		return 0, io.EOF
	}
	n := c.chunkSize
	if n > len(p) {
		n = len(p)
	}
	if n > len(c.data) {
		n = len(c.data)
	}
	copy(p[:n], c.data[:n])
	c.data = c.data[n:]
	return n, nil
}

func TestFilterRFBClientStreamDropsInputInViewMode(t *testing.T) {
	var clientStream bytes.Buffer
	var expectedForward bytes.Buffer

	// Handshake: version (12B) + security type None (1B) + ClientInit (1B).
	handshake := append([]byte("RFB 003.008\n"), 1, 1)
	clientStream.Write(handshake)
	expectedForward.Write(handshake)

	// SetPixelFormat (type 0, 20 bytes) -> MUST forward.
	setPixel := make([]byte, 20)
	setPixel[0] = rfbMsgSetPixelFormat
	setPixel[4] = 32
	clientStream.Write(setPixel)
	expectedForward.Write(setPixel)

	// SetEncodings (type 2, 2 encodings -> 12 bytes) -> MUST forward.
	setEnc := make([]byte, 12)
	setEnc[0] = rfbMsgSetEncodings
	binary.BigEndian.PutUint16(setEnc[2:4], 2)
	binary.BigEndian.PutUint32(setEnc[4:8], 7)
	binary.BigEndian.PutUint32(setEnc[8:12], 0)
	clientStream.Write(setEnc)
	expectedForward.Write(setEnc)

	// KeyEvent (type 4, 8 bytes) -> MUST DROP.
	keyEv := []byte{rfbMsgKeyEvent, 1, 0, 0, 0, 0, 0, 'a'}
	clientStream.Write(keyEv)

	// PointerEvent (type 5, 6 bytes) -> MUST DROP.
	ptrEv := []byte{rfbMsgPointerEvent, 1, 0, 100, 0, 200}
	clientStream.Write(ptrEv)

	// ClientCutText (type 6, 8 bytes + "secret") -> MUST DROP.
	cut := make([]byte, 8)
	cut[0] = rfbMsgClientCutText
	binary.BigEndian.PutUint32(cut[4:8], 6)
	clientStream.Write(cut)
	clientStream.WriteString("secret")

	// FramebufferUpdateRequest (type 3, 10 bytes) -> MUST forward.
	fbReq := []byte{rfbMsgFramebufferUpdate, 1, 0, 0, 0, 0, 5, 0, 3, 32}
	clientStream.Write(fbReq)
	expectedForward.Write(fbReq)

	// Feed 3 bytes at a time to test fragmented WebSocket frame boundaries.
	var out bytes.Buffer
	if err := FilterRFBClientStream(&chunkedReader{data: clientStream.Bytes(), chunkSize: 3}, &out, true); err != nil {
		t.Fatalf("FilterRFBClientStream(view): %v", err)
	}
	if !bytes.Equal(out.Bytes(), expectedForward.Bytes()) {
		t.Fatalf("filtered bytes mismatch:\ngot:  %x\nwant: %x", out.Bytes(), expectedForward.Bytes())
	}

	// Control mode must forward everything verbatim.
	var ctrlOut bytes.Buffer
	if err := FilterRFBClientStream(bytes.NewReader(clientStream.Bytes()), &ctrlOut, false); err != nil {
		t.Fatalf("FilterRFBClientStream(control): %v", err)
	}
	if !bytes.Equal(ctrlOut.Bytes(), clientStream.Bytes()) {
		t.Fatal("control mode altered RFB stream")
	}
}

func TestFilterRFBClientStreamRejectsUnknownMessageInViewMode(t *testing.T) {
	var clientStream bytes.Buffer
	clientStream.Write([]byte("RFB 003.008\n"))
	clientStream.Write([]byte{1, 1})
	clientStream.Write([]byte{99, 0, 0, 0})

	var out bytes.Buffer
	if err := FilterRFBClientStream(bytes.NewReader(clientStream.Bytes()), &out, true); err == nil {
		t.Fatal("expected unknown RFB message type to fail closed in view mode")
	}
}
