package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Addr                string
	CORSOrigins         []string
	RobotPassword       string
	DeviceToken         string
	DeviceID            string
	SessionTTL          time.Duration
	DataDir             string
	CalibrationInterval time.Duration
	CalibrationWindow   time.Duration
	SupabaseURL         string
	SupabaseServiceKey  string
	SupabaseBucket      string
	PlantName           string
	AIServiceURL        string
	RadioEnabled        bool
	RadioPort           string
	RadioBaud           int
}

// Load membaca konfigurasi dari .env / environment lalu memvalidasinya.
// Server produksi tidak boleh jalan dengan kredensial kosong atau bawaan,
// jadi kegagalan validasi dikembalikan sebagai error agar proses berhenti.
func Load() (Config, error) {
	loadDotEnv(".env")

	c := Config{
		Addr:                env("ADDR", ":8080"),
		CORSOrigins:         split(env("CORS_ORIGINS", "")),
		RobotPassword:       env("ROBOT_PASSWORD", ""),
		DeviceToken:         env("DEVICE_TOKEN", ""),
		DeviceID:            env("DEVICE_ID", "kira-01"),
		SessionTTL:          duration(env("SESSION_TTL", "12h"), 12*time.Hour),
		DataDir:             env("DATA_DIR", "./data"),
		CalibrationInterval: duration(env("CALIBRATION_INTERVAL", "30m"), 30*time.Minute),
		CalibrationWindow:   duration(env("CALIBRATION_WINDOW", "15s"), 15*time.Second),
		SupabaseURL:         strings.TrimRight(env("SUPABASE_URL", ""), "/"),
		SupabaseServiceKey:  env("SUPABASE_SERVICE_ROLE_KEY", ""),
		SupabaseBucket:      env("SUPABASE_BUCKET", "kira-snapshots"),
		PlantName:           env("PLANT_NAME", "Cabai (A1)"),
		AIServiceURL:        normalizeURL(env("AI_SERVICE_URL", "")),
		RadioEnabled:        envBool("RADIO_ENABLED", false),
		RadioPort:           env("RADIO_PORT", ""),
		RadioBaud:           envInt("RADIO_BAUD", 921600),
	}
	return c, c.Validate()
}

// Nilai contoh/bawaan yang pernah dipakai di dokumentasi dan firmware.
// Menolaknya mencegah server produksi berjalan dengan kredensial yang umum diketahui.
var weakSecrets = map[string]bool{
	"kira123":                true,
	"change-me":              true,
	"change-me-device-token": true,
	"password":               true,
	"admin":                  true,
	"12345678":               true,
}

const minSecretLen = 8

// Validate memastikan semua konfigurasi wajib terisi dan aman untuk produksi.
// Semua masalah dikumpulkan sekaligus supaya bisa diperbaiki dalam satu kali coba.
func (c Config) Validate() error {
	var problems []string

	checkSecret := func(name, v string) {
		switch {
		case v == "":
			problems = append(problems, name+" wajib diisi")
		case weakSecrets[strings.ToLower(v)]:
			problems = append(problems, name+" masih memakai nilai bawaan/contoh")
		case len(v) < minSecretLen:
			problems = append(problems, fmt.Sprintf("%s minimal %d karakter", name, minSecretLen))
		}
	}
	checkSecret("ROBOT_PASSWORD", c.RobotPassword)
	checkSecret("DEVICE_TOKEN", c.DeviceToken)
	if c.RobotPassword != "" && c.RobotPassword == c.DeviceToken {
		problems = append(problems, "ROBOT_PASSWORD dan DEVICE_TOKEN tidak boleh sama")
	}

	if !c.SupabaseEnabled() {
		problems = append(problems, "SUPABASE_URL dan SUPABASE_SERVICE_ROLE_KEY wajib diisi (data harus tersimpan permanen)")
	}

	if len(c.CORSOrigins) == 0 {
		problems = append(problems, "CORS_ORIGINS wajib diisi dengan origin website KIRA")
	}
	for _, o := range c.CORSOrigins {
		if o == "*" {
			problems = append(problems, `CORS_ORIGINS tidak boleh "*"; sebutkan origin website secara eksplisit`)
			break
		}
	}

	if c.RadioEnabled {
		if c.RadioPort == "" {
			problems = append(problems, "RADIO_PORT wajib diisi bila RADIO_ENABLED=true (mis. /dev/ttyUSB0 atau COM5)")
		}
		if c.RadioBaud < 9600 || c.RadioBaud > 4000000 {
			problems = append(problems, "RADIO_BAUD harus antara 9600 dan 4000000")
		}
	}

	if len(problems) == 0 {
		return nil
	}
	return errors.New(strings.Join(problems, "; "))
}

func (c Config) SupabaseEnabled() bool {
	return c.SupabaseURL != "" && c.SupabaseServiceKey != ""
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func split(v string) []string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func duration(v string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on", "ya":
		return true
	case "0", "false", "no", "off", "tidak":
		return false
	default:
		return fallback
	}
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

// normalizeURL menambahkan skema kalau lupa ditulis (mis. "xxx.up.railway.app").
// Host lokal/LAN memakai http, selain itu https.
func normalizeURL(v string) string {
	v = strings.TrimRight(strings.TrimSpace(v), "/")
	if v == "" || strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") {
		return v
	}
	for _, p := range []string{"localhost", "127.", "10.", "192.168.", "172."} {
		if strings.HasPrefix(v, p) {
			return "http://" + v
		}
	}
	return "https://" + v
}
