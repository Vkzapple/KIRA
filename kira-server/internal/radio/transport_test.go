package radio

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"kira/server/internal/ws"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	payload := []byte(`{"type":"telemetry","soil":42}`)
	if err := WriteFrame(&buf, FrameRadio, payload); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}

	typ, got, err := NewFrameReader(&buf).Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if typ != FrameRadio {
		t.Fatalf("typ = %d, mau %d", typ, FrameRadio)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, mau %q", got, payload)
	}
}

func TestFrameReaderResync(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("boot garbage KR?")
	if err := WriteFrame(&buf, FrameLog, []byte("halo")); err != nil {
		t.Fatal(err)
	}
	buf.WriteString("\r\n")
	if err := WriteFrame(&buf, FrameRadio, []byte(`{"type":"hello"}`)); err != nil {
		t.Fatal(err)
	}

	fr := NewFrameReader(&buf)
	typ, payload, err := fr.Read()
	if err != nil || typ != FrameLog || string(payload) != "halo" {
		t.Fatalf("frame pertama = (%d, %q, %v)", typ, payload, err)
	}
	typ, payload, err = fr.Read()
	if err != nil || typ != FrameRadio || string(payload) != `{"type":"hello"}` {
		t.Fatalf("frame kedua = (%d, %q, %v)", typ, payload, err)
	}
}

func TestFrameChecksumRejected(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, FrameRadio, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	raw := append([]byte(nil), buf.Bytes()...)
	raw[len(raw)-1] ^= 0xff // rusak checksum

	buf.Reset()
	buf.Write(raw)
	if err := WriteFrame(&buf, FrameRadio, []byte("ok")); err != nil {
		t.Fatal(err)
	}

	typ, payload, err := NewFrameReader(&buf).Read()
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if typ != FrameRadio || string(payload) != "ok" {
		t.Fatalf("frame = (%d, %q), frame rusak seharusnya dilewati", typ, payload)
	}
}

func TestTransportBridgesRobot(t *testing.T) {
	serverSide, clientSide := net.Pipe()
	defer serverSide.Close()

	hub := ws.NewHub(testLogger(), nil, ws.Hooks{})
	tr := New("/dev/null", 921600, testLogger(), hub)
	tr.open = func() (io.ReadWriteCloser, error) { return clientSide, nil }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go tr.Run(ctx)

	type frame struct {
		typ     byte
		payload []byte
	}
	frames := make(chan frame, 32)
	go func() {
		fr := NewFrameReader(serverSide)
		for {
			typ, payload, err := fr.Read()
			if err != nil {
				close(frames)
				return
			}
			frames <- frame{typ, payload}
		}
	}()

	nextFrame := func(timeout time.Duration) (frame, bool) {
		t.Helper()
		select {
		case f, ok := <-frames:
			return f, ok
		case <-time.After(timeout):
			return frame{}, false
		}
	}

	writeJSON := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteFrame(serverSide, FrameRadio, b); err != nil {
			t.Fatalf("tulis frame: %v", err)
		}
	}

	writeJSON(map[string]any{
		"type": "hello", "deviceId": "kira-01-dev", "name": "KIRA Dev",
		"kind": "esp32dev", "firmware": "2.0.0", "ip": "radio",
	})
	eventually(t, 2*time.Second, func() bool { return hub.ControllerOnline() })

	writeJSON(map[string]any{"type": "telemetry", "soil": 37, "soilRaw": 2048, "ch2": 25})
	eventually(t, 2*time.Second, func() bool {
		tel, ok := hub.LatestTelemetry()
		return ok && tel.Soil == 37 && tel.Ch2 == 25
	})

	// Perintah dashboard harus keluar sebagai frame utuh menuju gateway.
	mapping := []byte(`{"name":"uji","steps":[{"action":"forward","duration":1000}]}`)
	hub.BroadcastMapping(mapping)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f, ok := nextFrame(time.Until(deadline))
		if !ok {
			t.Fatal("tidak menerima mapping lewat radio")
		}
		if f.typ != FrameRadio {
			continue
		}
		var msg struct {
			Type    string          `json:"type"`
			Mapping json.RawMessage `json:"mapping"`
		}
		if err := json.Unmarshal(f.payload, &msg); err != nil {
			t.Fatalf("payload bukan JSON: %v", err)
		}
		if msg.Type == "mapping" {
			if !bytes.Equal(msg.Mapping, mapping) {
				t.Fatalf("mapping = %s, mau %s", msg.Mapping, mapping)
			}
			break
		}
	}

	tr.detach()
	eventually(t, 2*time.Second, func() bool { return !hub.ControllerOnline() })
}

func eventually(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("kondisi tidak terpenuhi sebelum timeout")
}
