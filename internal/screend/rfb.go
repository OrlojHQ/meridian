package screend

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

const (
	rfbMsgSetPixelFormat    = 0
	rfbMsgSetEncodings      = 2
	rfbMsgFramebufferUpdate = 3
	rfbMsgKeyEvent          = 4
	rfbMsgPointerEvent      = 5
	rfbMsgClientCutText     = 6
	rfbMsgSetDesktopSize    = 251
	maxRFBCutTextBytes      = 1 << 20
	maxRFBEncodings         = 1024
	maxRFBScreens           = 16
	rfbVersionLen           = 12

	rfbSecurityNone = 1
)

// rfbVersion38 is the only protocol version a view-mode client may speak.
// Older versions change the handshake (RFB 3.3 has no client security-type
// byte), which would desynchronize the filter from the server.
var rfbVersion38 = []byte("RFB 003.008\n")

// viewEncodingAllowed reports whether a view-mode client may advertise an
// encoding. It admits framebuffer encodings and the pseudo-encodings that only
// change how the server draws. Anything that makes a client send messages the
// view filter does not frame (continuous updates, fences, extended clipboard,
// QEMU key and audio events, xvp, GII, extended mouse buttons) is removed, so
// the client never enables it.
func viewEncodingAllowed(encoding int32) bool {
	switch {
	case encoding >= 0 && encoding <= 255:
		return true
	case encoding >= -32 && encoding <= -23: // JPEG quality level
		return true
	case encoding >= -256 && encoding <= -247: // compression level
		return true
	case encoding >= -512 && encoding <= -412: // fine-grained JPEG quality
		return true
	case encoding >= -768 && encoding <= -763: // JPEG subsampling
		return true
	}
	switch encoding {
	case -223, // DesktopSize
		-224,       // LastRect
		-239,       // Cursor
		-240,       // XCursor
		-260,       // Tight PNG
		-307,       // DesktopName
		-308,       // ExtendedDesktopSize
		-314,       // CursorWithAlpha
		0x574d5664: // VMware cursor
		return true
	}
	return false
}

// FilterRFBClientStream copies RFB client-to-server bytes from src to dst.
// When viewOnly is true, it requires the RFB 3.8 handshake with security type
// None, forces a shared session, strips encodings that would make the client
// send unframed messages, and drops all input messages (KeyEvent=4,
// PointerEvent=5, ClientCutText=6, SetDesktopSize=251) so a read-only viewer
// cannot interfere with an active agent. Anything else fails closed.
func FilterRFBClientStream(src io.Reader, dst io.Writer, viewOnly bool) error {
	if !viewOnly {
		_, err := io.Copy(dst, src)
		return err
	}
	br := bufio.NewReaderSize(src, 32<<10)

	// 1. Client ProtocolVersion: exactly "RFB 003.008\n".
	ver := make([]byte, rfbVersionLen)
	if _, err := io.ReadFull(br, ver); err != nil {
		return err
	}
	if string(ver) != string(rfbVersion38) {
		return fmt.Errorf("RFB protocol version %q is not allowed in view mode", ver)
	}
	if _, err := dst.Write(ver); err != nil {
		return err
	}

	// 2. Client SecurityType selection: only None (Xvnc offers nothing else).
	secType, err := br.ReadByte()
	if err != nil {
		return err
	}
	if secType != rfbSecurityNone {
		return fmt.Errorf("RFB security type %d is not allowed in view mode", secType)
	}
	if _, err := dst.Write([]byte{secType}); err != nil {
		return err
	}

	// 3. ClientInit: a viewer never takes the session exclusively.
	if _, err := br.ReadByte(); err != nil {
		return err
	}
	if _, err := dst.Write([]byte{1}); err != nil {
		return err
	}

	// 4. Normal RFB client-to-server message loop.
	for {
		msgType, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch msgType {
		case rfbMsgSetPixelFormat:
			buf := make([]byte, 20)
			buf[0] = msgType
			if _, err := io.ReadFull(br, buf[1:]); err != nil {
				return err
			}
			if _, err := dst.Write(buf); err != nil {
				return err
			}

		case rfbMsgSetEncodings:
			hdr := make([]byte, 4)
			hdr[0] = msgType
			if _, err := io.ReadFull(br, hdr[1:]); err != nil {
				return err
			}
			count := int(binary.BigEndian.Uint16(hdr[2:4]))
			if count > maxRFBEncodings {
				return errors.New("RFB SetEncodings count exceeds limit")
			}
			payload := make([]byte, count*4)
			if _, err := io.ReadFull(br, payload); err != nil {
				return err
			}
			kept := make([]byte, 0, len(payload))
			for i := 0; i < len(payload); i += 4 {
				if viewEncodingAllowed(int32(binary.BigEndian.Uint32(payload[i : i+4]))) {
					kept = append(kept, payload[i:i+4]...)
				}
			}
			binary.BigEndian.PutUint16(hdr[2:4], uint16(len(kept)/4))
			if _, err := dst.Write(append(hdr, kept...)); err != nil {
				return err
			}

		case rfbMsgFramebufferUpdate:
			buf := make([]byte, 10)
			buf[0] = msgType
			if _, err := io.ReadFull(br, buf[1:]); err != nil {
				return err
			}
			if _, err := dst.Write(buf); err != nil {
				return err
			}

		case rfbMsgKeyEvent:
			// 1 byte type + 7 bytes payload -> DROP in view mode.
			if _, err := io.CopyN(io.Discard, br, 7); err != nil {
				return err
			}

		case rfbMsgPointerEvent:
			// 1 byte type + 5 bytes payload -> DROP in view mode.
			if _, err := io.CopyN(io.Discard, br, 5); err != nil {
				return err
			}

		case rfbMsgClientCutText:
			// 1 byte type + 3 bytes padding + 4 bytes length + text -> DROP in view mode.
			// A negative (extended clipboard) length fails closed: the
			// extension is never negotiated for a viewer.
			hdr := make([]byte, 7)
			if _, err := io.ReadFull(br, hdr); err != nil {
				return err
			}
			textLen := int64(int32(binary.BigEndian.Uint32(hdr[3:7])))
			if textLen < 0 || textLen > maxRFBCutTextBytes {
				return errors.New("RFB ClientCutText length is out of bounds")
			}
			if _, err := io.CopyN(io.Discard, br, textLen); err != nil {
				return err
			}

		case rfbMsgSetDesktopSize:
			// 1 byte type + 1 pad + 2 width + 2 height + 1 numScreens + 1 pad + 16*numScreens -> DROP in view mode.
			hdr := make([]byte, 7)
			if _, err := io.ReadFull(br, hdr); err != nil {
				return err
			}
			numScreens := int(hdr[5])
			if numScreens > maxRFBScreens {
				return errors.New("RFB SetDesktopSize screens exceed limit")
			}
			if _, err := io.CopyN(io.Discard, br, int64(numScreens)*16); err != nil {
				return err
			}

		default:
			// Fail closed on unknown client-to-server RFB message types in view mode
			// so framing cannot be desynchronized to smuggle input events.
			return fmt.Errorf("unsupported RFB client message type %d in view mode", msgType)
		}
	}
}

func (s *Server) handleRFB(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("mode")
	if mode == "" {
		mode = "view"
	}
	if mode != "view" && mode != "control" {
		writeJSONError(w, http.StatusBadRequest, "invalid_mode")
		return
	}
	viewOnly := mode != "control"

	vncConn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(r.Context(), "unix", s.config.VNCSocket)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "vnc_unavailable")
		return
	}
	defer vncConn.Close()

	wsConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"binary"},
		// meridiand is the only peer: the API is reachable over the tunnel only.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer wsConn.CloseNow()
	wsConn.SetReadLimit(4 << 20)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Pipe WebSocket binary frames into an io.Pipe so FilterRFBClientStream can
	// parse RFB messages cleanly across arbitrary WebSocket frame boundaries.
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		defer pw.Close()
		for {
			msgType, data, err := wsConn.Read(ctx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageBinary {
				continue
			}
			if _, err := pw.Write(data); err != nil {
				return
			}
		}
	}()

	errCh := make(chan error, 2)
	go func() {
		err := FilterRFBClientStream(pr, vncConn, viewOnly)
		// Unblock the reader goroutine if the filter stopped first.
		_ = pr.CloseWithError(errors.New("RFB filter stopped"))
		_ = vncConn.Close()
		errCh <- err
	}()
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := vncConn.Read(buf)
			if n > 0 {
				if writeErr := wsConn.Write(ctx, websocket.MessageBinary, buf[:n]); writeErr != nil {
					errCh <- writeErr
					return
				}
			}
			if err != nil {
				errCh <- err
				return
			}
		}
	}()

	<-errCh
	cancel()
}
