# KIRA — Web + Backend + ESP32 Dev + ESP32-CAM

Sistem pemantauan tanaman dan kendali robot:

- **Website** (Next.js + TypeScript) untuk melihat foto/sensor dan mengirim perintah.
- **Backend** (Go + chi) sebagai satu-satunya WebSocket hub, penyimpan riwayat, dan jembatan ke Supabase.
- **ESP32 Dev** menggerakkan 3 servo langsung dari PWM ESP32 (GPIO 13 kamera naik/turun, GPIO 14 kamera kiri/kanan, GPIO 23 probe tanah), 2 motor lewat modul driver **L298N**, membaca soil moisture + ultrasonik depan & belakang, lalu mengirim telemetry **lewat radio NRF24L01** (tanpa WiFi).
- **Gateway radio** (ESP32 + NRF24L01, dihubungkan USB ke server) menjembatani backend Go dengan ESP32 Dev. Modul ini **bukan LoRa**: jangkauannya puluhan meter (line of sight), bukan kilometer.
- **ESP32 Dev punya 2 mode**: **manual** (tuas website) dan **otomatis** (mengikuti file mapping + ultrasonik depan; probe turun otomatis saat pot terdeteksi ultrasonik belakang).
- **ESP32-CAM** memakai Roboflow **hanya untuk deteksi objek**; foto disimpan saat objek terdeteksi (atau capture manual), lalu penyakit diprediksi model ML KIRA. CAM ikut menerima status mode dari backend.

```
                    ┌──────────────────────────────┐
                    │  Website (Next.js :3000)     │
                    │  • login password            │
                    │  • controller + Vision AI    │
                    │  • foto & sensor             │
                    └──────────────┬───────────────┘
                          REST + WebSocket
                    ┌──────────────▼───────────────┐
                    │  kira-server (Go :8080)      │
                    │  • /ws/dashboard             │
                    │  • /ws/device (CAM)          │
                    │  • jembatan serial radio     │
                    └───┬──────────────────┬───────┘
              USB serial│                  │ws://…/ws/device
                    ┌───▼──────────┐  ┌────▼─────────┐
                    │ ESP32 Radio  │  │ ESP32-CAM    │
                    │ Gateway      │  │ kamera+AI    │
                    │ + NRF24L01   │  └──────────────┘
                    └───┬──────────┘
                2.4 GHz │ (NRF24L01)
                    ┌───▼──────────┐
                    │ ESP32 Dev    │
                    │ servo+sensor │
                    └──────────────┘
                              │
                    ┌─────────▼─────────┐
                    │ Supabase          │
                    │ Postgres+Storage  │
                    └───────────────────┘
```

ESP32 Dev **tidak memakai WiFi**: semua perintah/telemetry lewat radio ke gateway, lalu gateway meneruskannya ke backend melalui USB serial. ESP32-CAM tetap memakai WiFi/WebSocket karena video butuh bandwidth besar. Perintah dari browser disiarkan ke device yang relevan (`move/probe/camera/servo` oleh Dev, `ai/capture` oleh CAM).

---

## 1. Struktur repo

```
kira-web/                    -> frontend Next.js
kira-server/                 -> backend Go + chi
  cmd/server/main.go            -> entrypoint
  internal/httpapi/             -> REST + auth
  internal/ws/hub.go            -> hub WebSocket
  internal/store/               -> Supabase (Postgres + Storage)
  supabase/schema.sql           -> skema database + bucket
ESP32DevController/…​.ino        -> firmware ESP32 Dev (radio NRF24)
ESP32RadioGateway/…​.ino         -> firmware gateway NRF24 <-> USB serial
ESP32CAMVision/…​.ino            -> firmware ESP32-CAM (WiFi)
README.md
```

---

## 2. Menjalankan backend

Butuh **Go 1.23+** (repo diuji dengan Go 1.27).

```bash
cd kira-server
copy .env.example .env      # Windows; Linux/macOS: cp .env.example .env
go mod tidy
go run ./cmd/server
```

`go run` otomatis membaca `.env`. Backend **hanya berjalan jika konfigurasi produksi lengkap dan aman**; kalau tidak, proses berhenti dengan daftar masalahnya. Tidak ada mode lokal/demo: data disimpan permanen di Supabase (lihat bagian 3).

Isi `.env` wajib:

```dotenv
ADDR=:8080
CORS_ORIGINS=https://kira.domain-anda.com      # origin website, tanpa "*"
ROBOT_PASSWORD=<acak, min. 8 karakter>
DEVICE_TOKEN=<acak, min. 8 karakter, beda dari password>
SUPABASE_URL=https://xxxx.supabase.co
SUPABASE_SERVICE_ROLE_KEY=eyJ...
```

`ROBOT_PASSWORD` dan `DEVICE_TOKEN` ditolak jika kosong, kurang dari 8 karakter, sama satu sama lain, atau memakai nilai contoh (`kira123`, `change-me-device-token`, dst.). Buat nilai acak, misalnya `openssl rand -hex 16`.

Kalau robot Dev dikendalikan lewat radio NRF24 (firmware 2.0.0), tambahkan:

```dotenv
RADIO_ENABLED=true
RADIO_PORT=/dev/ttyUSB0     # Windows: COM5
RADIO_BAUD=921600
```

Biarkan `RADIO_ENABLED=false` bila masih memakai firmware Dev lama yang
tersambung WiFi/WebSocket.

Uji cepat:

```bash
curl http://localhost:8080/api/health
# {"ok":true,"store":"supabase","time":"..."}
```

### Endpoint

| Method | Path | Akses | Fungsi |
|---|---|---|---|
| GET | `/api/health` | publik | status server + mode store |
| POST | `/api/auth/login` | publik | `{password}` → token sesi |
| POST | `/api/auth/logout` | sesi | hapus token |
| GET | `/api/state` | sesi | ringkasan device + telemetry + snapshot |
| GET | `/api/telemetry/latest` | publik | sampel sensor terakhir |
| GET | `/api/telemetry?limit=` | sesi | riwayat sensor |
| GET | `/api/snapshots/latest` | publik | foto terakhir |
| GET | `/api/snapshots?limit=` | publik | daftar foto |
| POST | `/api/snapshots` | device | upload JPEG/PNG (raw atau multipart) |
| POST | `/api/detections` | device | catat deteksi tanpa foto |
| GET | `/ws/dashboard?token=` | sesi | WebSocket browser |
| GET | `/ws/device?token=` | device | WebSocket ESP32-CAM (Dev memakai radio) |
| GET | `/api/mapping` | sesi | file mapping aktif + metadata (204 bila belum ada) |
| POST | `/api/mapping` | sesi | unggah/ganti SATU file mapping JSON (multipart field `file`) |
| DELETE | `/api/mapping` | sesi | hapus mapping aktif |
| POST | `/api/cam/frame` | device | frame JPEG mentah dari ESP32-CAM (query `id,w,h,src`) |
| GET | `/api/cam/stream?token=` | sesi | MJPEG realtime untuk `<img src>` |
| GET | `/api/cam/latest.jpg?token=` | sesi | satu frame terakhir |
| GET | `/api/cam/state` | sesi | frame/fps + hasil AI + status CAM terakhir |
| GET | `/api/calibration/sessions?limit=` | sesi | daftar sesi log kalibrasi probe (terbaru dulu) + jadwal berikutnya |
| POST | `/api/calibration/run` | sesi | jalankan satu sesi sekarang (menunggu jendela sampling) |
| GET | `/api/calibration/sessions/{id}` | sesi | satu sesi lengkap dengan sampel telemetry |
| GET | `/api/calibration/sessions/{id}/pdf` | sesi | unduh laporan PDF sesi |

Device mengirim token lewat header `X-Device-Token` (HTTP) atau query `?token=` (WebSocket, karena ESP32 tidak bisa set header dengan mudah).

---

## 3. Supabase

1. Buat project di <https://supabase.com>.
2. Buka **SQL Editor**, tempel isi `kira-server/supabase/schema.sql`, jalankan.
   Skrip ini membuat tabel `devices`, `telemetry`, `snapshots`, `detections`, mengaktifkan RLS, dan membuat bucket Storage publik `kira-snapshots`.

   > Kalau log backend menampilkan `PGRST205 Could not find the table 'public.telemetry'`,
   > berarti skrip ini belum dijalankan di project Supabase yang dipakai `.env`.
   > Skrip aman dijalankan ulang; bagian migrasi akan menambahkan kolom baru
   > seperti `motor_left` dan `motor_right` untuk telemetry 2 motor.
3. Buka **Project Settings → API**, salin:
   - **Project URL** → `SUPABASE_URL`
   - **service_role key** → `SUPABASE_SERVICE_ROLE_KEY` (jangan pernah dipakai di frontend)
4. Isi `.env`:

```dotenv
SUPABASE_URL=https://xxxx.supabase.co
SUPABASE_SERVICE_ROLE_KEY=eyJ...
SUPABASE_BUCKET=kira-snapshots
```

Restart backend; `/api/health` akan menampilkan `"store":"supabase"`.

---

## 4. Menjalankan frontend

```bash
cd kira-web
npm install
npm run dev
```

`.env.local`:

```dotenv
NEXT_PUBLIC_API_URL=https://api.domain-anda.com   # WAJIB, alamat backend KIRA

# Roboflow Workflows: DETEKSI OBJEK saja (server-side, jangan pakai NEXT_PUBLIC_)
ROBOFLOW_API_KEY=xxxxxxxxxxxxxxxx
ROBOFLOW_WORKFLOW_URL=https://serverless.roboflow.com/evelly-khanza/workflows/leaf-detection-and-count-1795394058974

# ML service untuk PREDIKSI penyakit cabai (server-side).
ML_SERVICE_URL=http://localhost:8000
```

Halaman **/ml-test** mengirim gambar (upload atau URL) ke route Next.js `/api/predict`.
Route itu memakai Roboflow Workflows **hanya untuk mencari bounding box**, lalu mengirim
gambar + box ke `ML_SERVICE_URL/predict`. Class penyakit, confidence, dan rekomendasi
selalu berasal dari model ML, bukan dari class Roboflow. API key dan URL ML tidak pernah
dikirim ke browser.

### 4b. Menjalankan ML service (khusus cabai)

```bash
cd kira-ml-service
pip install -r requirements.txt
python main.py          # port 8000
```

Model `kira_ml_model.joblib` dilatih dari dataset cabai `dhenyd/chili-plant-disease`
(5 kelas: healthy, leaf curl, leaf spot, whitefly, yellowish). Notebook training ada di
`kaggle_kernel/kira_ml.ipynb`, dan versi script ada di `kira-ml-service/train_chili.py`.

Backend memanggil `AI_SERVICE_URL/analyze` setelah foto dari ESP32-CAM tersimpan.
Endpoint `POST /predict` dipakai frontend untuk klasifikasi per kotak deteksi.

Buka <http://localhost:3000>, klik **Hubungkan robot**, masukkan `ROBOT_PASSWORD`.

- Backend/robot harus memakai host yang bisa dijangkau browser. Kalau diuji dari HP, ganti `localhost` dengan IP laptop dan sesuaikan `CORS_ORIGINS`.
- `NEXT_PUBLIC_API_URL` wajib diisi dan ikut tertanam saat `npm run build`. Jika kosong, tombol **Hubungkan robot** nonaktif dan UI menampilkan peringatan konfigurasi.
- Controller dan Kamera terkunci sampai robot terhubung.

---

## 5. Library Arduino

Arduino IDE → **Tools → Manage Libraries**:

| Library | Versi | Dipakai |
|---|---|---|
| **ArduinoJson** | **7.x** | parsing JSON |
| **RF24** (TMRh20) | 1.6.x | radio NRF24L01 di Dev + gateway |
| **WebSockets** (Markus Sattler / Links2004) | 2.4.1+ | hanya ESP32-CAM (WiFi) |

Board package: **esp32 by Espressif** (2.0.14+ atau 3.x). `esp32-camera` sudah termasuk.

> Kode memakai `JsonDocument` (ArduinoJson 7). ArduinoJson 6 akan gagal compile.

---

## 6. Wiring ESP32 Dev

### Servo langsung ke ESP32 (tanpa PCA9685)

Tiga servo diberi sinyal PWM langsung dari GPIO ESP32. Tidak ada modul I2C,
sehingga satu titik kegagalan (PCA9685) hilang. GPIO 21/22 sekarang dipakai
SPI radio NRF24L01.

| Servo | Pin sinyal ESP32 Dev | Fungsi |
|---|---|---|
| Servo 0 | **GPIO 13** | kamera tilt (naik/turun) |
| Servo 1 | **GPIO 14** | kamera pan (kiri/kanan) |
| Servo 2 | **GPIO 23** | probe tanah (turun/naik) |

| Kabel servo | Sambungkan ke | Catatan |
|---|---|---|
| Signal (oranye/kuning) | GPIO 13 / 14 / 23 | sinyal 3.3V dari ESP32, aman untuk SG90 |
| V+ (merah) | **+5V adaptor/BEC terpisah** | **jangan** dari 3V3 atau 5V pin ESP32 |
| GND (coklat/hitam) | GND adaptor **dan** GND ESP32 | GND wajib disatukan (common ground) |

- Pakai adaptor 5V minimal 2–3 A kalau 3 servo SG90 bergerak bersamaan.
- Tambahkan kapasitor **470–1000 µF** antara +5V dan GND dekat servo untuk
  menahan lonjakan arus; tanpa ini ESP32 bisa brownout/reset saat servo bergerak.
- Ketiga servo dikontrol **terpisah** (tidak diselaraskan). Kalau salah satu servo
  bergerak kebalik karena posisi mekanik, atur per servo:

```cpp
#define SERVO1_INVERT  true     // balik arah servo 1
#define SERVO1_OFFSET  0        // geser sudut (derajat), misal 5
```

- Pin yang dipakai firmware: GPIO 13/14/23. Hindari GPIO 0/2/12/15 (strapping),
  6–11 (flash), dan 34–39 (input only).

### Radio NRF24L01 (ESP32 Dev)

ESP32 Dev memakai NRF24L01 sebagai **satu-satunya jalur kontrol & telemetry**.
SPI di-remap supaya tidak bentrok dengan servo/ultrasonik. Karena GPIO 18
dipakai CE, **ECHO ultrasonik depan pindah ke GPIO 36**.

| NRF24L01 | ESP32 Dev | Catatan |
|---|---|---|
| GND | GND | |
| VCC | **3V3** | jangan 5 V; beri kapasitor 10–100 µF dekat modul |
| CE | **GPIO 18** | |
| CSN | **GPIO 4** | |
| SCK | **GPIO 22** | |
| MOSI | **GPIO 21** | |
| MISO | **GPIO 35** | GPIO 35 input-only, aman untuk MISO |
| IRQ | — | tidak dipakai |

- Modul PA+LNA butuh arus lonjakan besar. Kalau robot reboot saat mengirim,
  tambahkan kapasitor 100 µF dan/atau turunkan `RADIO_PA_LEVEL` ke `RF24_PA_LOW`.
- Jangan memberi daya NRF24 dari pin 5V. Tegangan modul 1.9–3.6 V.
- Alamat & channel harus sama dengan gateway: `KIRA1`/`KIRA2`, channel **100**,
  data rate **1 Mbps**.
- NRF24 bukan LoRa. Jangkauan normal 30–100 m tanpa penghalang; tembok/besi
  akan memotongnya drastis.

### Modul L298N = driver 2 motor DC

> **L298N adalah modul H-bridge 2 kanal.**
> Kanal A (ENA/IN1/IN2) → motor kiri, kanal B (ENB/IN3/IN4) → motor kanan.
> Node ini tidak memakai sensor hujan.

| L298N | ESP32 Dev / supply | Catatan |
|---|---|---|
| ENA | **GPIO 26** | PWM kecepatan motor kiri, 20 kHz |
| IN1 | **GPIO 27** | arah motor kiri |
| IN2 | **GPIO 25** | arah motor kiri |
| ENB | **GPIO 33** | PWM kecepatan motor kanan, 20 kHz |
| IN3 | **GPIO 32** | arah motor kanan |
| IN4 | **GPIO 16** | arah motor kanan |
| GND | GND | **GND harus sama dengan supply motor** |
| +12V | supply motor | 7–12V; **jangan** dari ESP32 |
| OUT1 / OUT2 | motor kiri | kanal A |
| OUT3 / OUT4 | motor kanan | kanal B |
| 5V | — | hanya untuk logic; **jangan** dipakai memberi daya ESP32 |

- **Lepas jumper ENA dan ENB** di modul L298N supaya PWM dari ESP32 benar-benar mengatur kecepatan. Kalau jumper dibiarkan, motor akan selalu berputar penuh.
- Jumper 5V onboard L298N: biarkan terpasang kalau supply motor 7–12V. Kalau supply >12V, lepas jumper dan beri 5V eksternal ke pin 5V.
- Logic L298N umumnya terbaca dari 3.3V ESP32 (ambang HIGH ±2.3V). Kalau arah motor tidak stabil, tambahkan level shifter 3.3V→5V.
- `move forward` → kedua motor maju. `move backward` → kedua motor mundur. `move stop` → ENA/ENB 0 dan semua IN LOW (coast).
- `move left` → motor kiri mundur + motor kanan maju (pivot kiri). `move right` → motor kiri maju + motor kanan mundur (pivot kanan). Belok sekarang aktif di tuas web.
- Firmware punya ramp 300 ms dan jeda 120 ms saat balik arah **per motor**, serta otomatis stop kalau link radio putus (2 telemetry berturut-turut gagal, ±4 detik).
- Penyesuaian kecepatan: `#define MOTOR_SPEED 180` (0–255) dan `#define MOTOR_RAMP_MS 300`.
- Kalau satu sisi berputar kebalik, set `MOTOR_LEFT_INVERT` / `MOTOR_RIGHT_INVERT` menjadi `1`, atau tukar kabel `OUT` sisi tersebut.
- L298N punya drop tegangan ±1.5–2V, jadi motor 12V akan menerima tegangan lebih rendah. Dua motor butuh supply lebih besar (minimal 2 A, sesuaikan dengan motor).

### Sensor

| Modul | Pin modul | ESP32 Dev |
|---|---|---|
| Soil moisture | VCC | 3V3 |
| | GND | GND |
| | AO | **GPIO 34** (ADC1) |
| HC-SR04 depan | VCC | 5V |
| | GND | GND |
| | TRIG | **GPIO 5** |
| | ECHO | **GPIO 36** (lewat pembagi tegangan 1k/2k ke 3.3V) |
| HC-SR04 belakang | VCC | 5V |
| | GND | GND |
| | TRIG | **GPIO 17** |
| | ECHO | **GPIO 19** (lewat pembagi tegangan 1k/2k ke 3.3V) |

- GPIO 34 hanya input, tanpa pull-up — memang untuk ADC.
- Gunakan **ADC1** (32–39) karena ADC2 tidak bisa dipakai saat WiFi aktif.
- HC-SR04 depan mengukur jarak hambatan di depan (cm). HC-SR04 belakang dipakai saat robot mundur: objek ≤ `REAR_OBSTACLE_CM` (20 cm) menghentikan motor, dan objek ≤ `POT_CM` (12 cm) menurunkan servo probe otomatis.
- Kedua ECHO 5V diturunkan ke 3.3V dengan pembagi tegangan 1k/2k sebelum masuk GPIO 36/19 supaya ESP32 tidak rusak. Jangkauan efektif ±2–400 cm, timeout 20 ms (±3.4 m).
- Ambang "objek dekat" default 20 cm (`OBSTACLE_CM`); firmware mengirim `distance`, `distanceValid`, `obstacle`, `rearDistance`, `rearDistanceValid`, `rearObstacle` tiap telemetry. Monitoring jarak ditampilkan di beranda (SensorCard) dan Controller (dua ProximityMeter).
- Tidak ada sensor hujan pada node ini. Modul L298N dipakai sebagai driver 2 motor DC.

---

## 7. Konfigurasi firmware

### ESP32 Dev (`ESP32DevController.ino`)

Firmware 2.0.0 **tidak memakai WiFi**. Semua komunikasi lewat NRF24:

```cpp
#define DEVICE_ID     "kira-01-dev"
#define DEVICE_NAME   "KIRA Dev"

#define PIN_RADIO_CE   18
#define PIN_RADIO_CSN  4
#define PIN_RADIO_SCK  22
#define PIN_RADIO_MISO 35
#define PIN_RADIO_MOSI 21
```

Alamat radio dan channel diatur di blok berikut (harus sama dengan gateway):

```cpp
#define RADIO_CHANNEL 100
#define RADIO_PA_LEVEL RF24_PA_HIGH
#define RADIO_DATA_RATE RF24_1MBPS
```

Kalau radio tidak terdeteksi, firmware mencoba ulang tiap 3 detik dan menulis
`[RADIO] NRF24 tidak terdeteksi` di Serial Monitor (115200).

Kalibrasi sensor (lihat Serial Monitor, print tiap 5 detik):

```cpp
#define SOIL_DRY_RAW 2600   // nilai saat sensor di udara
#define SOIL_WET_RAW 1100   // nilai saat sensor di air
```

Cara kalibrasi:
1. Upload, buka Serial Monitor **115200**.
2. Lihat baris `[SENSOR] soil raw=...`.
3. Catat nilai kering dan basah, masukkan ke 2 define di atas.

Mode otomatis (sesuaikan dengan mekanik):

```cpp
#define OBSTACLE_CM       20   // jarak aman depan
#define REAR_OBSTACLE_CM  20   // jarak aman belakang
#define POT_CM            12   // objek belakang <= ini -> probe turun
#define AUTO_SPEED       150   // duty maju otomatis
#define PROBE_DOWN_ANGLE  25   // sudut probe turun (sesuaikan!)
#define PROBE_UP_ANGLE    90   // sudut probe naik
#define PROBE_HOLD_MS   2500   // probe naik lagi setelah 2,5 dtk
```

Mapping disimpan di backend sebagai **satu file JSON aktif** (maksimal 32 KB
dan 48 langkah, sama dengan batas RAM firmware). Unggah dari halaman Controller
(tombol **Unggah file** / **Ganti file**), lalu firmware langsung menerima
mapping lewat radio NRF24 (dipecah menjadi paket 32 byte oleh gateway).
Contoh file ada di `kira-web/public/mapping-contoh.json`
(juga bisa diunduh dari halaman Controller).

Format mapping:

```json
{
  "name": "Kebun cabai A",
  "loop": true,
  "steps": [
    { "action": "forward", "ms": 3000, "speed": 150 },
    { "action": "turn_right", "ms": 700, "speed": 140 },
    { "action": "backward", "ms": 900, "speed": 120 },
    { "action": "probe_down", "angle": 25, "ms": 1500 },
    { "action": "probe_up", "angle": 90, "ms": 1200 },
    { "action": "camera", "ch0": 120, "ch1": 60, "ms": 400 },
    { "action": "stop", "ms": 800 }
  ]
}
```

Action yang didukung: `forward`, `backward`, `turn_left`, `turn_right`, `stop`,
`probe_down`, `probe_up`, `wait`, `camera`/`servo` (field `ch0`, `ch1`, `ch2`).
`ms` = durasi langkah (milidetik). Karena robot belum punya encoder/IMU, mapping
bersifat **open-loop berbasis waktu**; ultrasonik depan tetap punya hak veto
untuk menghentikan dan menghindar. Tanpa mapping, mode otomatis berjalan
patroli maju dan menghindar sendiri.

Board: **ESP32 Dev Module** (Partition Scheme: **Default 4MB with spiffs (1.2MB APP/1.5MB SPIFFS)** atau skema lain yang mendukung OTA).

### Gateway radio (`ESP32RadioGateway.ino`)

Gateway adalah ESP32 kedua yang dihubungkan ke server lewat USB. Upload dengan
Board **ESP32 Dev Module**; tidak ada kredensial WiFi di sketch ini.

| NRF24L01 | ESP32 Gateway |
|---|---|
| GND | GND |
| VCC | **3V3** + kapasitor 10–100 µF |
| CE | **GPIO 4** |
| CSN | **GPIO 5** |
| SCK | **GPIO 18** |
| MOSI | **GPIO 23** |
| MISO | **GPIO 19** |
| IRQ | — |

Aktifkan di `.env` backend, lalu jalankan ulang server:

```dotenv
RADIO_ENABLED=true
RADIO_PORT=/dev/ttyUSB0     # Windows: COM5
RADIO_BAUD=921600
```

Saat gateway terhubung, log backend menampilkan
`gateway radio terhubung`. Kalau robot hidup, muncul `device terhubung` dan
halaman Controller menampilkan telemetry seperti biasa. Robot mengirim `hello`
tiap 5 detik, jadi server yang baru dijalankan ulang akan menemukannya otomatis.

> Upload mapping lewat radio memerlukan waktu ±2–5 detik untuk file 32 KB.
> Jangan mengunggah dua mapping berturut-turut saat transfer pertama masih
> berjalan; gateway hanya menampung satu pesan besar.

### ESP32-CAM (`ESP32CAMVision.ino`)

```cpp
#define WIFI_SSID "GANTI_SSID"
#define WIFI_PASS "GANTI_PASSWORD"

#define BACKEND_HOST  "192.168.1.10"
#define BACKEND_PORT  8080
#define DEVICE_TOKEN  "ISI_SAMA_PERSIS_DENGAN_DEVICE_TOKEN_BACKEND"
#define DEVICE_ID     "kira-01-cam"
```

Roboflow:

```cpp
#define ROBOFLOW_API_KEY "xxxxxxxxxxxxxxxx"
#define ROBOFLOW_MODEL   "leaf-uqpn1"     // model DETEKSI OBJEK, bukan penyakit
#define ROBOFLOW_VERSION "3"
#define ROBOFLOW_CONF    "30"             // threshold 0-100
#define TARGET_DEFAULT   "*"              // "*" = semua objek; boleh "leaf"
```

Perilaku scan:

```cpp
#define AUTO_ARM_ON_BOOT false   // true = langsung scan otomatis
#define SCAN_INTERVAL_MS 8000    // tiap 8 detik saat armed
```

### Setting Arduino IDE untuk ESP32-CAM

| Setting | Nilai |
|---|---|
| Board | **AI Thinker ESP32-CAM** |
| PSRAM | **Enabled** |
| Partition Scheme | **Huge APP (3MB No OTA/1MB SPIFFS)** |
| Upload Speed | 115200 (kalau gagal, turunkan) |
| Port | port USB-TTL |

Cara flash:
1. Hubungkan **GPIO0 → GND**.
2. Tekan **RST**, lepas, lalu lepas GPIO0 dari GND.
3. Klik Upload.
4. Setelah selesai, tekan **RST** sekali lagi.
5. Buka Serial Monitor 115200 untuk melihat IP kamera.

> ESP32-CAM butuh arus cukup. Kalau reboot terus saat WiFi/TLS, pakai adaptor 5V 1A.

---

## 8. Setup Roboflow (Hosted Inference)

1. Daftar di <https://roboflow.com>, buat **Project → Object Detection**.
2. Upload & anotasi gambar, lalu **Train**.
3. Buka **Deploy → Hosted Infer**.
4. Salin **Model ID**, **Version**, dan **API Key**.
5. Pastikan nama class (mis. `person`, `bottle`) sama dengan isi target.

Format request firmware (body **base64**, bukan JPEG mentah; firmware meng-encode dengan mbedtls):

```
POST https://detect.roboflow.com/<MODEL>/<VERSION>?api_key=<KEY>&confidence=40&overlap=30
Content-Type: application/x-www-form-urlencoded
<base64 dari JPEG>
```

Firmware memakai `WiFiClientSecure::setInsecure()`. Untuk produksi, ganti dengan `setCACert()`.

### Website — Roboflow Workflows

Halaman `/ml-test` memakai **Workflows serverless** (bukan `detect.roboflow.com`), dengan request JSON:

```http
POST https://serverless.roboflow.com/<workspace>/workflows/<workflow-id>
Authorization: Bearer <ROBOFLOW_API_KEY>
Content-Type: application/json

{"inputs":{"image":{"type":"base64","value":"<base64 JPEG>"}}}
```

Route `kira-web/src/app/api/predict/route.ts` memakai endpoint ini **hanya untuk deteksi
objek**, lalu memanggil ML service:

- API key dibaca dari `ROBOFLOW_API_KEY` di `.env.local` (server-side).
- Upload file dikonversi ke base64; mengirim `imageUrl` akan memakai `{"type":"url"}`.
- Box hasil Roboflow dikirim ke `ML_SERVICE_URL/predict` bersama gambar.
- Class penyakit, confidence, dan rekomendasi berasal dari model ML cabai.
- Kalau Roboflow gagal/tidak ada box, gambar tetap diklasifikasi utuh oleh ML.

Kalau muncul `401 Unauthorized api_key ... not authorized for serverless inference`, buat API key baru di **Roboflow → Settings → API Keys** yang aktif untuk Serverless API, lalu restart `npm run dev`.

---

## 9. Alur pemakaian

1. Jalankan backend dan frontend.
2. Hubungkan gateway radio ke USB server, aktifkan `RADIO_ENABLED`, lalu nyalakan ESP32 Dev. Serial Monitor menampilkan `Siap. Menunggu gateway radio...` dan telemetry mulai masuk ke website.
3. Nyalakan ESP32-CAM → konek ke backend yang sama.
4. Buka website → **Hubungkan robot** → masukkan password.
5. Beranda menampilkan foto terakhir + kondisi kebun (soil moisture, status driver motor L298N, status kamera).
6. Buka **Controller**:
   - pilih **Mode robot**: **Manual** (tuas website) atau **Otomatis** (mapping + ultrasonik). Saat otomatis, tuas dinonaktifkan dan robot berjalan sendiri; tombol **Hentikan otomatis** kembali ke manual,
   - unggah/ganti **file mapping** JSON. Satu file aktif; file baru langsung menggantikan yang lama dan dikirim ke firmware,
   - tuas analog untuk maju/mundur dan belok kiri/kanan (pivot) dengan kecepatan proporsional (semakin jauh digeser, semakin cepat). Posisi tuas terkunci: motor terus berjalan sampai tombol **Berhenti** ditekan,
   - radar jarak **depan** dan **belakang**; saat mundur, objek dekat menghentikan motor dan pot menurunkan probe otomatis,
   - slider servo untuk kalibrasi (servo 0 kamera naik/turun, servo 1 kamera kiri/kanan, servo 2 probe tanah),
   - tombol kamera naik/turun, kamera kiri/kanan, dan probe tanah naik/turun,
   - **Vision AI**: isi target, klik **Mulai pantau**, atau **Foto + AI sekarang** untuk satu kali scan.
7. Saat Roboflow di ESP32-CAM menemukan target/anomali:
   - ESP32-CAM menyimpan JPEG, mengunggah ke backend (`POST /api/snapshots`),
   - backend menyimpan metadata (Supabase) dan menyiarkan event `snapshot` lewat WebSocket,
   - backend memanggil ML service (`AI_SERVICE_URL/analyze`) di background, lalu menyiarkan
     snapshot yang sudah berisi `analysis`,
   - beranda memakai hasil `analysis` dari backend; kalau belum ada, beranda memanggil
     `/api/predict` (Roboflow deteksi + ML klasifikasi),
   - kotak deteksi, class penyakit, confidence, dan rekomendasi tampil di kartu **Foto terakhir**.
     Analisis hanya berjalan sekali per foto; tombol **Ulangi** memaksa analisis ulang.
   - Kalau tab belum terhubung ke WebSocket, kartu tetap memeriksa `/api/snapshots/latest`
     tiap 15 detik sebagai cadangan.
8. Buka **Kalibrasi** untuk melihat log probe tanah: satu sesi otomatis tiap 30 menit,
   lengkap dengan tanggal, jam WIB, nilai `soilRaw`, persen kelembapan, dan unduhan PDF.
9. Data sensor dikirim tiap 2 detik dan disimpan maksimal tiap 5 detik.

### Log kalibrasi probe tanah (otomatis)

Fitur ini **tidak mengubah firmware dan tidak menggerakkan servo**. Backend hanya
merekam telemetry sensor tanah yang sudah dikirim ESP32 Dev:

1. Setiap `CALIBRATION_INTERVAL` (default `30m`, mengikuti batas jam bulat/tengah jam)
   backend mengambil sampel telemetry selama `CALIBRATION_WINDOW` (default `15s`).
2. Satu sesi berisi beberapa sampel, lalu dirangkum: raw rata-rata/min/max, persen
   rata-rata, status kering, dan selisih persen terhadap sesi sebelumnya.
3. Taruh probe di **tanah basah** lalu biarkan mengering. Halaman **Kalibrasi** menampilkan
   urutan sesi sehingga penurunan kelembapan dari waktu ke waktu terlihat.
4. Setiap sesi disimpan sebagai file di server:
   `kira-server/data/calibration/YYYY/MM/DD/<id>.json` dan `<id>.log`.
5. Klik **Unduh PDF** pada sesi (atau buka `/api/calibration/sessions/<id>/pdf`) untuk
   laporan A4 berisi identitas sesi, ringkasan, dan tabel semua sampel.
6. **Jalankan sekarang** membuat sesi tambahan tanpa menunggu jadwal; sesi otomatis
   berikutnya tidak berubah.
7. Jika ESP32 Dev sedang offline, sesi tetap dicatat dengan status `offline` agar celah
   data terlihat. Folder `DATA_DIR` harus persisten (bukan disk sementara container).

Kalibrasi dua titik (`SOIL_DRY_RAW`/`SOIL_WET_RAW`) tetap dilakukan manual lewat Serial
Monitor seperti di bagian [7](#7-konfigurasi-firmware).

---

## 10. Protokol WebSocket

> ESP32 Dev (firmware 2.0.0) memakai pesan JSON yang sama, tetapi dikirim lewat
> radio NRF24 ke gateway lalu dibungkus frame biner di serial USB. Backend
> memperlakukannya seperti device WebSocket, jadi format di bawah tetap berlaku.

### Dashboard (browser) → server

```json
{"type":"mode","mode":"auto"}
{"type":"mode","mode":"manual"}
{"type":"move","dir":"forward","speed":180,"id":"...","ts":123}
{"type":"probe","dir":"down"}
{"type":"camera","dir":"up"}
{"type":"camera","dir":"left"}
{"type":"servo","ch0":120,"ch1":60,"ch2":45}
{"type":"ai","armed":true,"target":"person"}
{"type":"capture"}
{"type":"power","on":true}
```

Server membalas `{"type":"ack","id":"...","forwarded":true}` atau `{"type":"error","message":"..."}`.

### Server → dashboard

```json
{"type":"ready","deviceOnline":true,"deviceId":"kira-01-dev","telemetry":{...}}
{"type":"device_status","deviceId":"kira-01-cam","online":true}
{"type":"telemetry","telemetry":{...},"deviceOnline":true}
{"type":"mapping_updated"}
{"type":"snapshot","snapshot":{"id":"...","imageUrl":"https://...","capturedAt":"..."}}
{"type":"detection","detection":{"class":"person","confidence":0.87,"imageUrl":"..."}}
```

### Device → server

```json
{"type":"hello","deviceId":"kira-01-dev","kind":"esp32dev","firmware":"1.6.0","ip":"192.168.1.50"}
{"type":"telemetry","soil":48,"soilRaw":1980,"distance":35,"distanceValid":true,"obstacle":false,
 "rearDistance":8,"rearDistanceValid":true,"rearObstacle":true,
 "mode":"auto","autoState":"step","mappingName":"Kebun cabai A","mappingSteps":12,
 "probeAuto":true,"ch0":90,"ch1":90,"ch2":25,
 "motor":180,"motorTarget":180,"motorLeft":180,"motorRight":180,
 "motorLeftTarget":180,"motorRightTarget":180,"rssi":-55,"uptime":300}
{"type":"ai_status","armed":true,"busy":false,"mode":"auto","target":"person"}
{"type":"detection","class":"person","confidence":0.87,"count":2,"imageUrl":"https://.../foto.jpg"}
```

Mapping dikirim server ke device sebagai:

```json
{"type":"mapping","mapping":{"name":"Kebun cabai A","loop":true,"steps":[...]}}
```

Saat mapping diganti lewat REST, server mengirim pesan `mapping` ke semua device
dan menyiarkan `mapping_updated` (berisi `meta`, tanpa file penuh) ke dashboard.
Device baru menerima mapping aktif tepat setelah `hello_ack`.

### Relay daya robot (ESP32-CAM)

ESP32-CAM mengendalikan modul relay 2 channel dengan **satu perintah** `{"type":"power","on":true|false}`
(tombol **Nyalakan robot** / **Matikan robot** di halaman Controller):

| Pin ESP32-CAM | Relay | Memutus/menyambung |
|---|---|---|
| GPIO13 | IN1 | catu ESP32 controller |
| GPIO14 | IN2 | catu L298N (supply motor) |
| 5V / GND | VCC / GND | catu modul relay (GND harus bersama) |

- Sisi beban: sumber daya -> terminal **COM**, lalu **NO** ke input daya controller / L298N (relay kering, jangan menyambungkan beban ke pin ESP32-CAM).
- Modul diasumsikan *active-LOW* (umumnya demikian). Kalau relay terbalik, ubah `RELAY_ACTIVE_LOW` di firmware.
- ON: relay controller menyala dulu, relay L298N menyusul `RELAY_L298N_DELAY_MS` (1,5 dtk) supaya motor tidak berkedut saat controller booting. OFF: L298N dimatikan dulu, lalu controller, langsung.
- Saat boot atau CAM reboot, kedua relay **MATI** (aman). Status dilaporkan lewat `ai_status.power` dan tampil di website.
- Hindari GPIO12 (strapping flash) dan GPIO16 (PSRAM) untuk relay.

### Debug kamera realtime (`/camera`)

Halaman **Kamera** di website (perlu terhubung ke robot) menampilkan:

- stream MJPEG dari ESP32-CAM dengan kotak deteksi Roboflow di atasnya (hijau = class target, kuning = class lain, putus-putus = kotak dari scan sebelumnya),
- hasil AI terakhir: kode HTTP Roboflow, waktu respons, jumlah deteksi, diagnosis otomatis (400/401/404/timeout/class tidak cocok),
- kesehatan CAM: RSSI, heap, PSRAM, uptime, IP, versi firmware,
- log kejadian live, serta tombol preview on/off + fps, scan AI sekarang, auto-scan, dan ubah target.

Alurnya: CAM mengirim frame ke `POST /api/cam/frame` (tiap scan, dan ±2 fps saat preview aktif), lalu mengirim `ai_result` lewat WebSocket. Backend menyiarkan `cam_frame`/`cam_result`/`cam_status`/`cam_log` ke dashboard. Preview hanya aktif saat halaman terbuka (keepalive tiap 10 detik; firmware mati otomatis setelah 30 detik tanpa keepalive) dan berhenti sementara saat CAM sedang scan AI.

Pesan tambahan:

```json
// dashboard -> CAM
{"type":"preview","on":true,"fps":2}
// CAM -> server
{"type":"ai_result","id":7,"ok":true,"http":200,"ms":1234,"w":640,"h":480,"matched":true,
 "best":"leaf","conf":0.8,"n":1,"target":"*",
 "preds":[{"c":"...","cf":0.8,"x":320,"y":240,"w":100,"h":80,"t":true}]}
{"type":"cam_log","msg":"..."}
```

Status kamera (`camOnline`, `camArmed`, `camBusy`, `camTarget`) hanya ditulis oleh pesan `ai_status` dari CAM. Telemetry dari Dev tidak menimpanya. Kalau CAM putus, backend menandai `camOnline=false` dan menyiarkannya.

---

## 11. Troubleshooting

| Gejala | Penyebab / solusi |
|---|---|
| Website: "Server aktif, tapi robot belum terhubung" | ESP32 belum konek. Untuk Dev: gateway radio belum terhubung / robot mati. Untuk CAM: `BACKEND_HOST` atau token beda |
| `[WS] backend terputus` berulang (CAM) | Backend tidak jalan / firewall memblokir port 8080 / salah IP |
| Log backend: `gateway radio belum bisa dibuka` | `RADIO_PORT` salah, kabel USB gateway lepas, atau pengguna tidak punya izin (`dialout` di Linux) |
| Log backend: `gateway radio terhubung` tapi device tidak muncul | Robot belum hidup, channel/alamat radio beda, atau kabel SPI/CE/CSN salah |
| Dev Serial: `[RADIO] NRF24 tidak terdeteksi` | Modul tidak dapat daya 3.3 V, MISO/SCK/MOSI tertukar, atau CSN/CE salah pin |
| Telemetry putus-putus / servo lambat | Daya NRF24 kurang (tambahkan kapasitor), jarak terlalu jauh, atau `RADIO_PA_LEVEL` terlalu tinggi untuk catu USB — coba `RF24_PA_LOW` |
| Robot berhenti sendiri saat radio putus | Fitur keamanan: 2 telemetry gagal berturut-turut memicu stop motor & keluar dari mode auto |
| `ws device upgrade gagal ... request origin not allowed` | Versi backend lama. Build/restart backend terbaru; endpoint device sekarang tidak memakai pengecekan Origin browser |
| `/api/telemetry/latest` 502 + log `PGRST205` | Tabel Supabase belum dibuat. Jalankan `kira-server/supabase/schema.sql` di SQL Editor |
| Backend langsung berhenti saat start | Baca pesan `konfigurasi tidak valid` di log: ada variabel `.env` yang kosong, lemah, atau masih nilai contoh |
| Login selalu 401 | `ROBOT_PASSWORD` di `.env` backend berbeda |
| Upload foto 401 | `DEVICE_TOKEN` firmware ≠ `.env` backend |
| Foto tidak muncul | Cek bucket Storage Supabase (harus publik) dan `SUPABASE_URL` |
| Servo tidak gerak | V+ servo belum diberi 5V terpisah, GND servo & ESP32 belum disatukan, atau sinyal tidak di GPIO 13/14/23 |
| Slider servo kembali ke sudut lama | Slider mengikuti telemetry robot. Kalau kembali disertai peringatan "belum mengonfirmasi", perintah tidak diterapkan ESP32 (Dev terputus/reset) atau servo membuat ESP32 brownout — pakai suplai 5V terpisah + kapasitor |
| Motor tidak berputar | `ENA`/`ENB` belum mendapat PWM, `IN1`–`IN4` tidak berubah, supply motor (+12V) belum diberi daya, GND logic vs motor belum disatukan, atau jumper ENA/ENB masih terpasang |
| Satu motor berputar kebalik | Set `MOTOR_LEFT_INVERT` / `MOTOR_RIGHT_INVERT` ke `1`, atau tukar kabel `OUT` sisi tersebut |
| Robot berputar saat maju | Salah satu motor terbalik; cek `MOTOR_LEFT_INVERT` / `MOTOR_RIGHT_INVERT` atau tukar kabel `OUT` |
| Belok tidak berfungsi | Pastikan `ENB`/`IN3`/`IN4` terhubung dan jumper `ENB` sudah dilepas |
| Servo bergetar / reset | Adaptor kurang arus; tambahkan kapasitor 470–1000 µF di V+ |
| Sensor soil selalu 0/100 | Kalibrasi `SOIL_DRY_RAW`/`SOIL_WET_RAW` belum sesuai |
| `HTTP -1` di log Roboflow | WiFi lemah / heap habis / API key salah. Pastikan PSRAM Enabled |
| `HTTP 401/403` Roboflow | API key salah atau model/version salah |
| Selalu "0 pred" | Nama class target tidak sama dengan class model, atau confidence terlalu tinggi |
| ESP32-CAM reboot saat inferensi | Daya kurang; pakai 5V 1A dan kabel pendek |
| Compile error `JsonDocument` | ArduinoJson masih versi 6 → upgrade ke 7.x |
| Kamera gagal init `0x105` | Koneksi kamera longgar / board bukan AI Thinker |
| CORS error di browser | Tambahkan origin frontend ke `CORS_ORIGINS` |

---

## 12. Catatan biaya & keamanan

- Setiap scan = 1 request inferensi Roboflow. Interval 8 detik ≈ 450 request/jam saat armed. Gunakan **Hentikan** kalau tidak dipakai.
- `service_role` Supabase hanya ada di backend. Jangan pernah menaruhnya di frontend.
- Token sesi disimpan di memori server (satu instance). Kalau backend di-scale, ganti dengan JWT/Redis.
- WebSocket device memakai token statis; untuk produksi pakai TLS (`wss://`) di belakang reverse proxy dan tetap jaga `DEVICE_TOKEN`.
- Radio NRF24L01 tidak punya autentikasi/encryption. Siapa pun dengan modul yang sama di channel/alamat yang sama bisa mengirim perintah. Ini keterbatasan modul, bukan bug. Untuk produksi jarak jauh, pertimbangkan LoRa (E32/SX127x) dengan enkripsi di level aplikasi.
- Firmware saat ini memakai `ws://`/`http://` polos karena diuji di LAN. Jangan expose port backend langsung ke internet tanpa TLS.
- `setInsecure()` mempermudah setup Roboflow tetapi tidak memverifikasi sertifikat. Untuk produksi, pasang root CA.
- Roboflow menerima gambar (base64); jangan arahkan kamera ke area privat tanpa izin.
