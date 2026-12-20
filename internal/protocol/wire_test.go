package protocol

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// frames is testdata/frames.json, a copy of bridge-gateway's
// internal/protocol/testdata/frames.json: an example of every frame.
type frames struct {
	Text []struct {
		Name      string          `json:"name"`
		Direction string          `json:"direction"`
		Frame     json.RawMessage `json:"frame"`
	} `json:"text"`
	Binary []struct {
		Name       string `json:"name"`
		Stream     string `json:"stream"`
		Seq        uint64 `json:"seq"`
		PayloadHex string `json:"payload_hex"`
		FrameHex   string `json:"frame_hex"`
	} `json:"binary"`
	BadBinary []struct {
		Name         string `json:"name"`
		FrameHex     string `json:"frame_hex"`
		FrameHexPfx  string `json:"frame_hex_prefix"`
		PayloadBytes int    `json:"payload_bytes"`
	} `json:"bad_binary"`
	BadText []string `json:"bad_text"`
}

func readFrames(t *testing.T) frames {
	t.Helper()
	b, err := os.ReadFile("testdata/frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var f frames
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Text) == 0 || len(f.Binary) == 0 {
		t.Fatal("frames.json has no frames")
	}
	return f
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sameJSON compares two JSON texts as values.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("%s: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func TestEveryTextFrameDecodesAndEncodesBack(t *testing.T) {
	for _, f := range readFrames(t).Text {
		m, err := Decode(f.Frame)
		if err != nil {
			t.Errorf("%s: %v", f.Name, err)
			continue
		}
		out, err := Encode(m)
		if err != nil {
			t.Fatal(err)
		}
		if !sameJSON(t, out, f.Frame) {
			t.Errorf("%s: encoded back as %s", f.Name, out)
		}
	}
}

func TestTheFramesTheBridgeReads(t *testing.T) {
	for _, f := range readFrames(t).Text {
		if f.Direction != "gateway_to_bridge" {
			continue
		}
		m, _ := Decode(f.Frame)
		switch m.Type {
		case TypeWelcome:
			var w Welcome
			if json.Unmarshal(m.Data, &w) != nil || w.Protocol != Version || w.HeartbeatSeconds != 30 || w.GatewayURL == "" || w.ConnID == "" {
				t.Errorf("%s: %+v", f.Name, w)
			}
		case TypeReportAck:
			var a ReportAck
			if json.Unmarshal(m.Data, &a) != nil || (a.Status != StatusOK && a.Status != StatusRetry && a.Status != StatusDropped) {
				t.Errorf("%s: %+v", f.Name, a)
			}
			if a.Status == StatusRetry && a.AfterMS != 5000 {
				t.Errorf("%s: after_ms %d", f.Name, a.AfterMS)
			}
		case TypeGoaway:
			var g Goaway
			if json.Unmarshal(m.Data, &g) != nil || g.ReconnectInMS != 1200 {
				t.Errorf("%s: %+v", f.Name, g)
			}
		case TypeAnswer, TypeHeartbeatAnswer:
			if m.Error != nil {
				e := m.Error.AsAnswerError()
				if e.Code == ErrRetry && (!e.Retry() || e.After != 5*time.Second) {
					t.Errorf("%s: %+v", f.Name, e)
				}
			} else if len(m.Data) == 0 {
				t.Errorf("%s: neither data nor error", f.Name)
			}
		case TypeStreamOpen:
			if _, ok := ParseUUID(m.ID); !ok {
				t.Errorf("%s: id %q", f.Name, m.ID)
			}
		}
	}
}

func TestBinaryFrames(t *testing.T) {
	f := readFrames(t)
	for _, b := range f.Binary {
		id, ok := ParseUUID(b.Stream)
		if !ok || id.String() != b.Stream {
			t.Fatalf("%s: stream %q", b.Name, b.Stream)
		}
		payload, frame := unhex(t, b.PayloadHex), unhex(t, b.FrameHex)
		if got := EncodeData(id, b.Seq, payload); !bytes.Equal(got, frame) {
			t.Errorf("%s: encoded %x, want %x", b.Name, got, frame)
		}
		d, err := DecodeData(frame)
		if err != nil || d.Stream != id || d.Seq != b.Seq || !bytes.Equal(d.Payload, payload) {
			t.Errorf("%s: decoded %+v, %v", b.Name, d, err)
		}
	}
	for _, b := range f.BadBinary {
		frame := unhex(t, b.FrameHex)
		if b.FrameHexPfx != "" {
			frame = append(unhex(t, b.FrameHexPfx), make([]byte, b.PayloadBytes)...)
		}
		if _, err := DecodeData(frame); err == nil {
			t.Errorf("%s: decoded", b.Name)
		}
	}
	full := EncodeData(UUID{}, 1, make([]byte, ChunkMax))
	if _, err := DecodeData(full); err != nil {
		t.Errorf("a full chunk: %v", err)
	}
}

func TestBadTextFrames(t *testing.T) {
	for _, s := range readFrames(t).BadText {
		if _, err := Decode([]byte(s)); err == nil {
			t.Errorf("%q decoded", s)
		}
	}
}

func TestUUIDs(t *testing.T) {
	for _, bad := range []string{"", "s1", "0193f6a1-2b3c-7d4e-8f50-6172839405a", "0193f6a1x2b3c-7d4e-8f50-6172839405a6", "0193f6a1-2b3c-7d4e-8f50-6172839405ag"} {
		if _, ok := ParseUUID(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	u, ok := ParseUUID("0193F6A1-2B3C-7D4E-8F50-6172839405A6")
	if !ok || u.String() != "0193f6a1-2b3c-7d4e-8f50-6172839405a6" {
		t.Errorf("upper case: %v %s", ok, u)
	}
	now := time.Now()
	v := NewUUIDv7(now)
	if v[6]>>4 != 7 || v[8]>>6 != 2 {
		t.Errorf("not a version 7 UUID: %s", v)
	}
	if !strings.HasPrefix(v.String(), NewUUIDv7(now).String()[:13]) {
		t.Error("two ids of the same millisecond start differently")
	}
}
