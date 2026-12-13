package ws

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"kira/server/internal/id"
	"kira/server/internal/model"
)

type Role string

const (
	RoleDashboard Role = "dashboard"
	RoleDevice    Role = "device"
)

const (
	writeWait  = 10 * time.Second
	pongWait   = 70 * time.Second
	pingPeriod = 25 * time.Second
	maxMsgSize = 1 << 20
	sendBuffer = 64
)

type Hooks struct {
	OnTelemetry func(model.Telemetry)
	OnDetection func(model.Detection)
	OnDevice    func(model.Device)
}

// Hub menyimpan koneksi dashboard (browser) dan device (ESP32),
// meneruskan perintah, dan menyiarkan telemetry/deteksi.
type Hub struct {
	log      *slog.Logger
	hooks    Hooks
	origins  []string
	upgrader websocket.Upgrader

	mu         sync.RWMutex
	clients    map[*Client]struct{}
	devices    map[string]*Client
	latest     model.Telemetry
	hasLatest  bool
	lastSeen   map[string]time.Time
	deviceInfo map[string]model.Device
	// deviceBoot menyimpan ID boot terakhir tiap device. Dipakai untuk
	// membedakan heartbeat hello dari device yang baru reboot, supaya
	// mapping tidak dikirim ulang tiap 5 detik tetapi tetap dikirim setelah
	// robot restart (koneksi radio tetap terlihat hidup di sisi gateway).
	deviceBoot map[string]string

	// Status kamera dikelola terpisah supaya telemetry Dev tidak menimpanya.
	camOnline bool
	camArmed  bool

	// Status relay daya robot (dilaporkan ESP32-CAM lewat ai_status.power).
	robotPower bool
	camBusy    bool
	camTarget  string

	// Data debug kamera terakhir (JSON mentah dari ESP32-CAM).
	lastCamResult []byte
	lastCamStatus []byte

	// File mapping aktif (JSON mentah). Dikirim ke device saat upload dan
	// saat device meminta / baru terhubung.
	mapping []byte
}

type Client struct {
	hub      *Hub
	conn     *websocket.Conn
	role     Role
	deviceID string

	// radio dikelola oleh transport NRF24 (bukan WebSocket). Bila terisi,
	// writePump memakai jalur ini sebagai ganti c.conn.
	radio func([]byte) error

	sendMu sync.Mutex
	closed bool
	send   chan []byte
}

// IsRadio melaporkan apakah client ini terhubung lewat gateway radio.
func (c *Client) IsRadio() bool {
	return c.radio != nil
}

// Closed melaporkan apakah kanal kirim client sudah ditutup.
func (c *Client) Closed() bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.closed
}

func NewHub(log *slog.Logger, origins []string, hooks Hooks) *Hub {
	h := &Hub{
		log:        log,
		hooks:      hooks,
		origins:    origins,
		clients:    make(map[*Client]struct{}),
		devices:    make(map[string]*Client),
		lastSeen:   make(map[string]time.Time),
		deviceInfo: make(map[string]model.Device),
		deviceBoot: make(map[string]string),
	}
	h.upgrader = websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 4096,
		CheckOrigin:     h.checkOrigin,
	}
	return h
}

func (h *Hub) checkOrigin(r *http.Request) bool {
	// Endpoint device sudah dilindungi DEVICE_TOKEN oleh middleware deviceAuth.
	// Library WebSocket di ESP32 bisa mengirim header Origin sembarang
	// (mis. http://<ip-backend>:8080), jadi jangan tolak berdasarkan Origin.
	if strings.HasPrefix(r.URL.Path, "/ws/device") {
		return true
	}

	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // bukan browser (ESP32 / tools)
	}
	for _, allowed := range h.origins {
		if allowed == "*" || strings.EqualFold(strings.TrimRight(allowed, "/"), strings.TrimRight(origin, "/")) {
			return true
		}
	}
	return false
}

func (h *Hub) ServeDashboard(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("ws dashboard upgrade gagal", "err", err)
		return
	}
	c := &Client{hub: h, conn: conn, role: RoleDashboard, send: make(chan []byte, sendBuffer)}
	h.register(c)
	h.sendReady(c)
	go c.writePump()
	c.readPump()
}

func (h *Hub) ServeDevice(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("ws device upgrade gagal", "err", err)
		return
	}
	c := &Client{hub: h, conn: conn, role: RoleDevice, send: make(chan []byte, sendBuffer)}
	h.register(c)
	go c.writePump()
	c.readPump()
}

// AttachRadio mendaftarkan device virtual yang bicara lewat gateway NRF24.
// Pesan dari robot disuntikkan lewat FeedRadio; perintah dari dashboard
// dikirim lewat fungsi send (frame serial ke gateway).
func (h *Hub) AttachRadio(send func([]byte) error) *Client {
	c := &Client{
		hub:   h,
		role:  RoleDevice,
		radio: send,
		send:  make(chan []byte, sendBuffer),
	}
	h.register(c)
	go c.writePump()
	return c
}

// FeedRadio meneruskan satu pesan JSON utuh dari robot ke hub, seolah-olah
// pesan itu datang dari koneksi WebSocket.
func (h *Hub) FeedRadio(c *Client, data []byte) {
	if c == nil {
		return
	}
	h.handleMessage(c, data)
}

// DetachRadio memutus device virtual radio dan menyiarkan status offline.
func (h *Hub) DetachRadio(c *Client) {
	if c == nil {
		return
	}
	h.unregister(c)
}

func (h *Hub) register(c *Client) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *Hub) unregister(c *Client) {
	h.mu.Lock()
	if _, ok := h.clients[c]; !ok {
		h.mu.Unlock()
		return
	}
	delete(h.clients, c)
	deviceID := c.deviceID
	isCurrent := deviceID != "" && h.devices[deviceID] == c
	if isCurrent {
		delete(h.devices, deviceID)
	}
	if !c.IsRadio() {
		delete(h.deviceBoot, deviceID)
	}
	last := h.lastSeen[deviceID]
	info := h.deviceInfo[deviceID]
	camGone := isCurrent && info.Kind == "esp32cam"
	var camState model.Telemetry
	if camGone {
		// Kamera yang putus tidak boleh tetap tampil "online" di dashboard.
		h.camOnline = false
		h.camBusy = false
		h.robotPower = false // CAM reboot/putus => relay kembali MATI
		if h.hasLatest {
			h.latest.CamOnline = false
			h.latest.CamBusy = false
			h.latest.RobotPower = false
			h.latest.CreatedAt = time.Now().UTC()
			camState = h.latest
		}
	}
	h.mu.Unlock()

	c.closeSend()
	if c.conn != nil {
		_ = c.conn.Close()
	}

	if camGone {
		h.broadcast(map[string]any{"type": "telemetry", "telemetry": camState, "deviceOnline": len(h.devices) > 0})
		h.log.Info("kamera terputus", "id", deviceID)
	}

	if isCurrent {
		h.broadcast(map[string]any{
			"type":             "device_status",
			"deviceId":         deviceID,
			"online":           false,
			"deviceOnline":     len(h.devices) > 0,
			"controllerOnline": h.controllerOnline(),
			"lastSeen":         last.UTC(),
		})
	}
	h.log.Info("client keluar", "role", c.role, "device", deviceID, "radio", c.radio != nil)
}

// controllerOnlineLocked melaporkan apakah ESP32 Dev (bukan CAM) terhubung.
// Pemanggil wajib memegang h.mu.
func (h *Hub) controllerOnlineLocked() bool {
	for deviceID := range h.devices {
		if !isCamKind(h.deviceInfo[deviceID].Kind) {
			return true
		}
	}
	return false
}

// controllerOnline versi aman dipanggil tanpa memegang lock.
func (h *Hub) controllerOnline() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.controllerOnlineLocked()
}

func (h *Hub) sendReady(c *Client) {
	h.mu.RLock()
	online := len(h.devices) > 0
	controller := h.controllerOnlineLocked()
	var latest model.Telemetry
	hasLatest := h.hasLatest
	if hasLatest {
		latest = h.latest
		latest.CamOnline = h.camOnline
		latest.CamArmed = h.camArmed
		latest.RobotPower = h.robotPower
		latest.CamBusy = h.camBusy
		latest.CamTarget = h.camTarget
	}
	var last time.Time
	deviceID := ""
	for did, d := range h.devices {
		deviceID = did
		_ = d
	}
	for _, t := range h.lastSeen {
		if t.After(last) {
			last = t
		}
	}
	h.mu.RUnlock()

	msg := map[string]any{
		"type":             "ready",
		"serverTime":       time.Now().UTC(),
		"deviceOnline":     online,
		"controllerOnline": controller,
	}
	if deviceID != "" {
		msg["deviceId"] = deviceID
	}
	if !last.IsZero() {
		msg["lastSeen"] = last.UTC()
	}
	if hasLatest {
		msg["telemetry"] = latest
	}
	c.enqueue(msg)
}

// ControllerOnline melaporkan apakah ESP32 Dev (bukan CAM) sedang terhubung.
func (h *Hub) ControllerOnline() bool {
	return h.controllerOnline()
}

// LatestTelemetry mengembalikan telemetry terakhir yang diterima dari device.
func (h *Hub) LatestTelemetry() (model.Telemetry, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.latest, h.hasLatest
}

// Snapshot mengembalikan kondisi terakhir untuk REST /api/state.
func (h *Hub) Snapshot() (t model.Telemetry, has bool, online bool, last time.Time, deviceID string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	has = h.hasLatest
	t = h.latest
	t.CamOnline = h.camOnline
	t.CamArmed = h.camArmed
	t.RobotPower = h.robotPower
	t.CamBusy = h.camBusy
	t.CamTarget = h.camTarget
	online = len(h.devices) > 0
	for did := range h.devices {
		deviceID = did
	}
	for _, ts := range h.lastSeen {
		if ts.After(last) {
			last = ts
		}
	}
	return
}

// Broadcast mengirim event ke semua dashboard.
func (h *Hub) Broadcast(v any) {
	h.broadcast(v)
}

// SetMapping menyimpan file mapping aktif (JSON mentah) di hub.
func (h *Hub) SetMapping(raw []byte) {
	h.mu.Lock()
	if len(raw) == 0 {
		h.mapping = nil
	} else {
		h.mapping = append([]byte(nil), raw...)
	}
	h.mu.Unlock()
}

// Mapping mengembalikan salinan file mapping aktif.
func (h *Hub) Mapping() []byte {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return append([]byte(nil), h.mapping...)
}

func (h *Hub) mappingMessage() ([]byte, bool) {
	raw := h.Mapping()
	if len(raw) == 0 {
		return nil, false
	}
	b, err := json.Marshal(map[string]any{
		"type":    "mapping",
		"mapping": json.RawMessage(raw),
	})
	if err != nil {
		return nil, false
	}
	return b, true
}

// BroadcastMapping mengirim file mapping aktif ke semua device. Dashboard
// cukup menerima notifikasi `mapping_updated` lalu mengambil file lewat REST.
func (h *Hub) BroadcastMapping(raw []byte) {
	h.SetMapping(raw)
	msg, ok := h.mappingMessage()
	if !ok {
		return
	}
	h.sendToControllers(msg)
}

// BroadcastMappingClear memberi tahu device bahwa mapping dihapus.
func (h *Hub) BroadcastMappingClear() {
	msg, _ := json.Marshal(map[string]any{"type": "mapping_clear"})
	h.sendToDevices(msg)
	h.broadcast(map[string]any{"type": "mapping_clear"})
}

func (h *Hub) broadcast(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	h.mu.RLock()
	dashboards := make([]*Client, 0, len(h.clients))
	for c := range h.clients {
		if c.role == RoleDashboard {
			dashboards = append(dashboards, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range dashboards {
		c.enqueueRaw(b)
	}
}

// isCamKind membedakan ESP32-CAM dari controller (ESP32 Dev). Firmware lama
// boleh tidak mengirim "kind"; anggap controller supaya mapping tetap terkirim.
func isCamKind(kind string) bool {
	return strings.EqualFold(strings.TrimSpace(kind), "esp32cam")
}

// sendToControllers mengirim data hanya ke device controller. Mapping tidak
// pernah dibutuhkan CAM, dan frame mapping (hingga 32 KB) lebih besar dari
// batas baca WebSocket default firmware CAM.
func (h *Hub) sendToControllers(data []byte) int {
	h.mu.RLock()
	targets := make([]*Client, 0, len(h.devices))
	for deviceID, c := range h.devices {
		if isCamKind(h.deviceInfo[deviceID].Kind) {
			continue
		}
		targets = append(targets, c)
	}
	h.mu.RUnlock()
	for _, c := range targets {
		c.enqueueRaw(data)
	}
	return len(targets)
}

func (h *Hub) sendToDevices(data []byte) int {
	h.mu.RLock()
	targets := make([]*Client, 0, len(h.devices))
	for _, d := range h.devices {
		targets = append(targets, d)
	}
	h.mu.RUnlock()
	for _, d := range targets {
		d.enqueueRaw(data)
	}
	return len(targets)
}

func (h *Hub) touch(c *Client) {
	h.mu.Lock()
	if c.deviceID != "" {
		h.lastSeen[c.deviceID] = time.Now()
	}
	h.mu.Unlock()
}

// helloState menentukan apakah hello ini berasal dari device baru atau device
// yang baru reboot. ID boot (kalau dikirim firmware) membedakan reboot dari
// heartbeat biasa.
func (h *Hub) helloState(c *Client, deviceID, boot string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	bound := deviceID != "" && c.deviceID == deviceID && h.devices[deviceID] == c
	if deviceID == "" {
		return !bound
	}
	if boot != "" && h.deviceBoot[deviceID] != boot {
		h.deviceBoot[deviceID] = boot
		return true // device baru atau baru reboot
	}
	return !bound
}

func (h *Hub) bindDevice(c *Client, deviceID string, info model.Device) {
	deviceID = sanitizeID(deviceID)
	if deviceID == "" {
		deviceID = "kira-device"
	}
	now := time.Now()
	info.ID = deviceID
	info.LastSeen = now

	h.mu.Lock()
	if _, ok := h.clients[c]; !ok {
		// Client sudah dilepas (mis. radio putus) saat hello diproses.
		h.mu.Unlock()
		return
	}
	c.deviceID = deviceID
	h.devices[deviceID] = c
	h.lastSeen[deviceID] = now
	h.deviceInfo[deviceID] = info
	h.mu.Unlock()

	h.broadcast(map[string]any{
		"type":             "device_status",
		"deviceId":         deviceID,
		"online":           true,
		"deviceOnline":     true,
		"controllerOnline": h.controllerOnline(),
		"lastSeen":         now.UTC(),
		"info":             info,
	})
	if h.hooks.OnDevice != nil {
		h.hooks.OnDevice(info)
	}
	h.log.Info("device terhubung", "id", deviceID, "ip", info.IP)
}

func (h *Hub) handleMessage(c *Client, data []byte) {
	var env struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		c.enqueue(map[string]any{"type": "error", "message": "JSON tidak valid"})
		return
	}
	if env.Type == "" {
		c.enqueue(map[string]any{"type": "error", "message": "field type wajib ada"})
		return
	}

	if c.role == RoleDashboard {
		h.handleDashboard(c, data, env.Type)
		return
	}
	h.handleDevice(c, data, env.Type)
}

func (h *Hub) handleDashboard(c *Client, data []byte, typ string) {
	switch typ {
	case "move", "probe", "camera", "servo", "ai", "capture", "preview", "cam", "power", "mode":
	case "ping":
		c.enqueue(map[string]any{"type": "pong"})
		return
	default:
		c.enqueue(map[string]any{"type": "error", "message": "perintah tidak dikenal: " + typ})
		return
	}

	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		c.enqueue(map[string]any{"type": "error", "message": "payload tidak valid"})
		return
	}
	cmdID, _ := payload["id"].(string)
	if cmdID == "" {
		cmdID = id.New()
		payload["id"] = cmdID
	}
	payload["ts"] = time.Now().UnixMilli()
	out, err := json.Marshal(payload)
	if err != nil {
		c.enqueue(map[string]any{"type": "error", "message": "gagal encode perintah"})
		return
	}

	if h.sendToDevices(out) == 0 {
		c.enqueue(map[string]any{"type": "error", "message": "Robot sedang offline. Periksa koneksi ESP32."})
		return
	}
	c.enqueue(map[string]any{"type": "ack", "id": cmdID, "forwarded": true})
}

func (h *Hub) handleDevice(c *Client, data []byte, typ string) {
	h.touch(c)

	switch typ {
	case "hello":
		var hello struct {
			DeviceID string `json:"deviceId"`
			Name     string `json:"name"`
			Kind     string `json:"kind"`
			Firmware string `json:"firmware"`
			IP       string `json:"ip"`
			Boot     string `json:"boot"`
		}
		_ = json.Unmarshal(data, &hello)
		devID := sanitizeID(hello.DeviceID)
		fresh := h.helloState(c, devID, hello.Boot)
		if fresh {
			h.bindDevice(c, hello.DeviceID, model.Device{
				Name:     hello.Name,
				Kind:     hello.Kind,
				Firmware: hello.Firmware,
				IP:       hello.IP,
			})
		}
		c.enqueue(map[string]any{
			"type":       "hello_ack",
			"deviceId":   devID,
			"serverTime": time.Now().UTC(),
		})
		// Mapping hanya dikirim saat device baru terikat. Firmware radio
		// mengirim hello berkala sebagai heartbeat; jangan kirim ulang
		// mapping 32 KB setiap kali hello.
		if fresh && !isCamKind(hello.Kind) {
			if msg, ok := h.mappingMessage(); ok {
				c.enqueueRaw(msg)
			}
		}

	case "mapping_get":
		if msg, ok := h.mappingMessage(); ok {
			c.enqueueRaw(msg)
		}

	case "telemetry":
		var t model.Telemetry
		if err := json.Unmarshal(data, &t); err != nil {
			return
		}
		if t.DeviceID == "" {
			t.DeviceID = c.deviceID
		}
		t.CreatedAt = time.Now().UTC()

		h.mu.Lock()
		// Status kamera hanya boleh ditulis oleh node CAM (ai_status),
		// supaya telemetry Dev tiap 2 detik tidak menimpa nilainya.
		t.CamOnline = h.camOnline
		t.CamArmed = h.camArmed
		t.RobotPower = h.robotPower
		t.CamBusy = h.camBusy
		t.CamTarget = h.camTarget
		h.latest = t
		h.hasLatest = true
		h.lastSeen[t.DeviceID] = time.Now()
		h.mu.Unlock()

		h.broadcast(map[string]any{
			"type":         "telemetry",
			"telemetry":    t,
			"deviceOnline": true,
		})
		if h.hooks.OnTelemetry != nil {
			h.hooks.OnTelemetry(t)
		}

	case "detection":
		var d model.Detection
		if err := json.Unmarshal(data, &d); err != nil {
			return
		}
		if d.DeviceID == "" {
			d.DeviceID = c.deviceID
		}
		d.CreatedAt = time.Now().UTC()
		if d.ID == "" {
			d.ID = id.New()
		}
		h.broadcast(map[string]any{"type": "detection", "detection": d})
		if h.hooks.OnDetection != nil {
			h.hooks.OnDetection(d)
		}

	case "ai_status":
		var ai struct {
			Armed  bool   `json:"armed"`
			Target string `json:"target"`
			Busy   bool   `json:"busy"`
			Power  bool   `json:"power"`
		}
		_ = json.Unmarshal(data, &ai)
		h.mu.Lock()
		h.lastCamStatus = append([]byte(nil), data...)
		h.camOnline = true
		h.camArmed = ai.Armed
		h.robotPower = ai.Power
		h.camBusy = ai.Busy
		h.camTarget = ai.Target
		if h.hasLatest {
			h.latest.CamOnline = true
			h.latest.CamArmed = ai.Armed
			h.latest.RobotPower = ai.Power
			h.latest.CamTarget = ai.Target
			h.latest.CamBusy = ai.Busy
			h.latest.CreatedAt = time.Now().UTC()
		}
		t := h.latest
		has := h.hasLatest
		h.mu.Unlock()

		if has {
			h.broadcast(map[string]any{"type": "telemetry", "telemetry": t, "deviceOnline": true})
		}
		h.broadcast(map[string]any{"type": "cam_status", "status": json.RawMessage(data)})

	case "ai_result":
		var m map[string]any
		if err := json.Unmarshal(data, &m); err != nil {
			return
		}
		m["type"] = "cam_result"
		m["serverTs"] = time.Now().UnixMilli()
		if b, err := json.Marshal(m); err == nil {
			h.mu.Lock()
			h.lastCamResult = b
			h.mu.Unlock()
		}
		h.broadcast(m)

	case "cam_log":
		var m struct {
			Msg string `json:"msg"`
		}
		if err := json.Unmarshal(data, &m); err != nil || m.Msg == "" {
			return
		}
		h.broadcast(map[string]any{"type": "cam_log", "msg": m.Msg, "ts": time.Now().UnixMilli()})

	case "ack", "pong":
		// keep-alive / konfirmasi, tidak perlu diteruskan

	default:
		h.log.Debug("pesan device tidak dikenal", "type", typ)
	}
}

func (c *Client) readPump() {
	defer func() {
		c.hub.unregister(c)
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMsgSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
		c.hub.touch(c)
		return nil
	})

	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
		c.hub.handleMessage(c, data)
	}
}

func (c *Client) writePump() {
	if c.radio != nil {
		// Device radio: tidak ada ping/pong WebSocket. Setiap pesan dikirim
		// sebagai satu frame utuh ke gateway.
		for msg := range c.send {
			if err := c.radio(msg); err != nil {
				c.hub.log.Warn("radio kirim gagal", "device", c.deviceID, "err", err)
				c.hub.unregister(c)
				return
			}
		}
		return
	}

	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (c *Client) enqueue(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	c.enqueueRaw(b)
}

func (c *Client) enqueueRaw(b []byte) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.closed {
		return
	}
	select {
	case c.send <- b:
	default:
		// klien lambat: buang pesan daripada memblokir hub
	}
}

func (c *Client) closeSend() {
	c.sendMu.Lock()
	if !c.closed {
		c.closed = true
		close(c.send)
	}
	c.sendMu.Unlock()
}

func sanitizeID(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
		if b.Len() >= 64 {
			break
		}
	}
	return b.String()
}

// CamLast mengembalikan hasil AI dan status terakhir dari ESP32-CAM (JSON mentah).
func (h *Hub) CamLast() (result, status []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.lastCamResult, h.lastCamStatus
}
