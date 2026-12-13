package radio

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go.bug.st/serial"

	"kira/server/internal/ws"
)

const (
	defaultBaud = 921600

	reconnectDelay = 3 * time.Second
	// Robot mengirim telemetry tiap 2 detik. Beri ruang untuk transfer mapping
	// (bisa beberapa detik) sebelum dianggap offline.
	radioSilenceTimeout = 30 * time.Second
	helloInterval       = 5 * time.Second
)

// Transport menjaga koneksi serial ke gateway NRF24 dan menjembatani pesan
// JSON robot ke hub, seolah device terhubung lewat WebSocket.
type Transport struct {
	log      *slog.Logger
	hub      *ws.Hub
	portName string
	baud     int
	open     func() (io.ReadWriteCloser, error)

	mu     sync.Mutex
	client *ws.Client
	w      io.Writer

	wmu    sync.Mutex
	lastRX atomic.Int64 // UnixNano
}

// New membuat transport untuk satu gateway radio.
func New(portName string, baud int, log *slog.Logger, hub *ws.Hub) *Transport {
	if baud <= 0 {
		baud = defaultBaud
	}
	t := &Transport{
		log:      log,
		hub:      hub,
		portName: portName,
		baud:     baud,
	}
	t.open = func() (io.ReadWriteCloser, error) {
		return serial.Open(t.portName, &serial.Mode{BaudRate: t.baud})
	}
	return t
}

// Run membuka gateway, membaca pesan robot, dan menyambung ulang otomatis.
func (t *Transport) Run(ctx context.Context) {
	go t.watchdog(ctx)

	for {
		if ctx.Err() != nil {
			return
		}
		conn, err := t.open()
		if err != nil {
			t.log.Warn("gateway radio belum bisa dibuka", "port", t.portName, "err", err)
			if !waitCtx(ctx, reconnectDelay) {
				return
			}
			continue
		}

		t.log.Info("gateway radio terhubung", "port", t.portName, "baud", t.baud)
		t.setWriter(conn)
		go func() {
			_ = t.send([]byte(`{"type":"hello_req"}`))
		}()
		t.readLoop(ctx, conn)
		t.setWriter(nil)
		t.detach()
		_ = conn.Close()
		t.log.Warn("gateway radio terputus", "port", t.portName)

		if !waitCtx(ctx, reconnectDelay) {
			return
		}
	}
}

func (t *Transport) readLoop(ctx context.Context, conn io.ReadWriteCloser) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	defer close(done)

	fr := NewFrameReader(conn)
	for {
		typ, payload, err := fr.Read()
		if err != nil {
			return
		}
		switch typ {
		case FrameRadio:
			if len(payload) == 0 {
				continue
			}
			t.lastRX.Store(time.Now().UnixNano())
			t.hub.FeedRadio(t.ensureClient(), payload)
		case FrameLog:
			msg := string(payload)
			if len(msg) > 500 {
				msg = msg[:500]
			}
			t.log.Info("gateway radio: " + msg)
		}
	}
}

// send menulis satu pesan JSON utuh ke gateway (nanti dipecah jadi paket
// radio oleh firmware gateway).
func (t *Transport) send(b []byte) error {
	t.mu.Lock()
	w := t.w
	t.mu.Unlock()
	if w == nil {
		return errors.New("gateway radio belum terhubung")
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return WriteFrame(w, FrameRadio, b)
}

func (t *Transport) ensureClient() *ws.Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client == nil || t.client.Closed() {
		t.client = t.hub.AttachRadio(t.send)
	}
	return t.client
}

func (t *Transport) detach() {
	t.mu.Lock()
	c := t.client
	t.client = nil
	t.mu.Unlock()
	if c != nil {
		t.hub.DetachRadio(c)
	}
}

func (t *Transport) setWriter(w io.Writer) {
	t.mu.Lock()
	t.w = w
	t.mu.Unlock()
}

// watchdog menandai robot offline bila tidak ada pesan, lalu meminta hello
// berkala supaya server yang baru hidup tetap menemukan robot.
func (t *Transport) watchdog(ctx context.Context) {
	ticker := time.NewTicker(helloInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.mu.Lock()
			c := t.client
			t.mu.Unlock()

			if c != nil && !c.Closed() {
				last := t.lastRX.Load()
				if last > 0 && time.Since(time.Unix(0, last)) > radioSilenceTimeout {
					t.detach()
					continue
				}
				continue
			}

			// Belum ada device: minta robot mengirim hello.
			if err := t.send([]byte(`{"type":"hello_req"}`)); err != nil {
				continue
			}
		}
	}
}

func waitCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
