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
)

// FilterRFBClientStream copies RFB client-to-server bytes from src to dst.
// When viewOnly is true, it tracks the RFB 3.8 handshake and drops all input
// messages (KeyEvent=4, PointerEvent=5, ClientCutText=6, SetDesktopSize=251)
// server-side so a read-only viewer cannot interfere with an active agent.
func FilterRFBClientStream(src io.Reader, dst io.Writer, viewOnly bool) error {
	if !viewOnly {
		_, err := io.Copy(dst, src)
		return err
	}
	br := bufio.NewReaderSize(src, 32<<10)

	// 1. Client ProtocolVersion (12 bytes: "RFB 003.008\n").
	ver := make([]byte, rfbVersionLen)
	if _, err := io.ReadFull(br, ver); err != nil {
		return err
	}
	if _, err := dst.Write(ver); err != nil {
		return err
	}

	// 2. Client SecurityType selection (1 byte).
	// Xvnc runs with -SecurityTypes None (type 1); if type 2 (VNCAuth) is ever
	// negotiated, also forward the 16-byte challenge response.
	secType, err := br.ReadByte()
	if err != nil {
		return err
	}
	if _, err := dst.Write([]byte{secType}); err != nil {
		return err
	}
	if secType == 2 {
		resp := make([]byte, 16)
		if _, err := io.ReadFull(br, resp); err != nil {
			return err
		}
		if _, err := dst.Write(resp); err != nil {
			return err
		}
	}

	// 3. ClientInit (1 byte: shared-flag).
	clientInit, err := br.ReadByte()
	if err != nil {
		return err
	}
	if _, err := dst.Write([]byte{clientInit}); err != nil {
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
			if _, err := dst.Write(hdr); err != nil {
				return err
			}
			if len(payload) > 0 {
				if _, err := dst.Write(payload); err != nil {
					return err
				}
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
			// 1 byte type + 3 bytes padding + 4 bytes uint32 length + text -> DROP in view mode.
			hdr := make([]byte, 7)
			if _, err := io.ReadFull(br, hdr); err != nil {
				return err
			}
			textLen := int64(binary.BigEndian.Uint32(hdr[3:7]))
			if textLen > maxRFBCutTextBytes {
				return errors.New("RFB ClientCutText exceeds limit")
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

	vncAddr := s.config.VNCAddress
	if vncAddr == "" {
		vncAddr = "127.0.0.1:5900"
	}
	vncConn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(r.Context(), "tcp", vncAddr)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "vnc_unavailable")
		return
	}
	defer vncConn.Close()

	wsConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols: []string{"binary"},
	})
	if err != nil {
		return
	}
	defer wsConn.Close(websocket.StatusNormalClosure, "")
	wsConn.SetReadLimit(4 << 20)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Pipe WebSocket binary frames into an io.Pipe so FilterRFBClientStream can
	// parse RFB messages cleanly across arbitrary WebSocket frame boundaries.
	pr, pw := io.Pipe()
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
		errCh <- FilterRFBClientStream(pr, vncConn, viewOnly)
		_ = vncConn.Close()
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
