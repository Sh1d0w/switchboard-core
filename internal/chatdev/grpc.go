package chatdev

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// The emulator's gRPC endpoint (android.emulation.control.EmulatorController), spoken with
// the standard library only: HTTP/2 without TLS on the device namespace's loopback, the two
// or three messages it needs encoded by hand. The launcher is its only client and calls
// getStatus and getScreenshot, nothing else: no request from a viewer reaches it.
//
// Measured with emulator 37.3.10 (spike S5): `-grpc <port> -grpc-use-token` binds 127.0.0.1
// and wants `authorization: Bearer <token>`, the token being the emulator's own, written as
// grpc.token in its discovery file (base64 with its padding); frames come top-down despite
// the proto's comment; both width and height must be given to scale.

type grpcClient struct {
	base, token string
	hc          *http.Client
}

func newGRPC(addr, token string) *grpcClient {
	var p http.Protocols
	p.SetUnencryptedHTTP2(true)
	return &grpcClient{base: "http://" + addr, token: token, hc: &http.Client{Transport: &http.Transport{Protocols: &p}}}
}

func (g *grpcClient) close() { g.hc.CloseIdleConnections() }

// unary calls a method with one message and reads one answer.
func (g *grpcClient) unary(ctx context.Context, method string, msg []byte, max int) ([]byte, error) {
	body := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(body[1:], uint32(len(msg)))
	body = append(body, msg...)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.base+"/android.emulation.control.EmulatorController/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	req.Header.Set("Authorization", "Bearer "+g.token)
	resp, err := g.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: http %d", method, resp.StatusCode)
	}
	if s := resp.Header.Get("Grpc-Status"); s != "" && s != "0" { // (an error without a body)
		return nil, fmt.Errorf("%s: grpc status %s", method, s)
	}
	var h [5]byte
	if _, err := io.ReadFull(resp.Body, h[:]); err != nil {
		if s := resp.Trailer.Get("Grpc-Status"); s != "" && s != "0" {
			return nil, fmt.Errorf("%s: grpc status %s", method, s)
		}
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	if h[0] != 0 {
		return nil, fmt.Errorf("%s: a compressed answer", method)
	}
	n := int(binary.BigEndian.Uint32(h[1:]))
	if n > max {
		return nil, fmt.Errorf("%s: an answer of %d bytes", method, n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(resp.Body, b); err != nil {
		return nil, err
	}
	return b, nil
}

// emuStatus is what getStatus says.
type emuStatus struct {
	Version  string
	UptimeMs uint64
	Booted   bool
}

func (g *grpcClient) status(ctx context.Context) (emuStatus, error) {
	b, err := g.unary(ctx, "getStatus", nil, 1<<20)
	if err != nil {
		return emuStatus{}, err
	}
	vs, err := pbParse(b)
	if err != nil {
		return emuStatus{}, err
	}
	var s emuStatus
	for _, v := range vs {
		switch v.num {
		case 1:
			s.Version = string(v.b)
		case 2:
			s.UptimeMs = v.u
		case 3:
			s.Booted = v.u == 1
		}
	}
	return s, nil
}

// frame is one screenshot: RGBA, top-down rows.
type frame struct {
	W, H     int
	Rotation int // 0 portrait, 1 landscape, 2 reverse portrait, 3 reverse landscape
	Pix      []byte
}

// screenshot asks for the screen scaled to fit w×h (RGBA8888).
func (g *grpcClient) screenshot(ctx context.Context, w, h int) (frame, error) {
	msg := pbField(nil, 1, 1) // format RGBA8888
	msg = pbField(msg, 3, uint64(w))
	msg = pbField(msg, 4, uint64(h))
	b, err := g.unary(ctx, "getScreenshot", msg, 64<<20)
	if err != nil {
		return frame{}, err
	}
	return parseImage(b)
}

func parseImage(b []byte) (frame, error) {
	var f frame
	vs, err := pbParse(b)
	if err != nil {
		return f, err
	}
	for _, v := range vs {
		switch v.num {
		case 1: // ImageFormat
			fs, err := pbParse(v.b)
			if err != nil {
				return f, err
			}
			for _, x := range fs {
				switch x.num {
				case 2: // Rotation
					rs, _ := pbParse(x.b)
					for _, r := range rs {
						if r.num == 1 {
							f.Rotation = int(r.u)
						}
					}
				case 3:
					f.W = int(x.u)
				case 4:
					f.H = int(x.u)
				}
			}
		case 4:
			f.Pix = v.b
		}
	}
	if f.W < 0 || f.H < 0 || f.W*f.H*4 != len(f.Pix) {
		if f.W == 0 && f.H == 0 { // (the display isn't on)
			return frame{}, nil
		}
		return frame{}, fmt.Errorf("a %dx%d screenshot of %d bytes", f.W, f.H, len(f.Pix))
	}
	return f, nil
}

// uniform: every pixel is the same colour (a device that shows nothing yet).
func (f frame) uniform() bool {
	if len(f.Pix) < 8 {
		return true
	}
	for i := 4; i+4 <= len(f.Pix); i += 4 {
		if !bytes.Equal(f.Pix[i:i+3], f.Pix[0:3]) {
			return false
		}
	}
	return true
}

// ---- minimal protobuf ----

func pbVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func pbField(b []byte, num int, v uint64) []byte { return pbVarint(pbVarint(b, uint64(num<<3)), v) }

type pbVal struct {
	num, wire int
	u         uint64
	b         []byte
}

var errPB = errors.New("a malformed protobuf message")

func pbParse(b []byte) ([]pbVal, error) {
	var out []pbVal
	for len(b) > 0 {
		k, n := binary.Uvarint(b)
		if n <= 0 {
			return nil, errPB
		}
		b = b[n:]
		v := pbVal{num: int(k >> 3), wire: int(k & 7)}
		switch v.wire {
		case 0:
			x, n := binary.Uvarint(b)
			if n <= 0 {
				return nil, errPB
			}
			v.u, b = x, b[n:]
		case 1:
			if len(b) < 8 {
				return nil, errPB
			}
			v.u, b = binary.LittleEndian.Uint64(b), b[8:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || uint64(len(b)-n) < l {
				return nil, errPB
			}
			v.b, b = b[n:n+int(l)], b[n+int(l):]
		case 5:
			if len(b) < 4 {
				return nil, errPB
			}
			v.u, b = uint64(binary.LittleEndian.Uint32(b)), b[4:]
		default:
			return nil, errPB
		}
		out = append(out, v)
	}
	return out, nil
}

// discoveryToken reads grpc.token from the emulator's discovery file (key=value lines; the
// value is everything after the first '=': base64 keeps its padding).
func discoveryToken(ini string) string {
	for _, l := range strings.Split(ini, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimRight(l, "\r"), "grpc.token="); ok {
			return v
		}
	}
	return ""
}
