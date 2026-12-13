/* =====================================================================
   ESP32 — Gateway Radio NRF24L01 untuk KIRA

   Fungsi:
     Menjembatani backend KIRA (Go) yang terhubung lewat USB serial
     dengan robot ESP32 Dev yang dikendalikan lewat radio NRF24L01.

     Backend  <--USB serial-->  ESP32 Gateway  <--NRF24 2.4 GHz-->  Robot

   Catatan penting:
     - NRF24L01 BUKAN LoRa. Jangkauannya puluhan meter (Line of Sight),
       bukan kilometer. Modul ini dipilih sesuai permintaan; bila butuh
       jangkauan jauh, ganti ke modul LoRa (E32/SX127x) dan sesuaikan
       firmware + backend.
     - Kedua modul NRF24 memakai alamat & channel yang sama dengan
       firmware robot (lihat ESP32DevController.ino).
     - Beri kapasitor 10-100 uF langsung di VCC/GND modul NRF24.
       Modul PA+LNA sebaiknya diberi catu 3.3 V terpisah yang kuat.

   Wiring NRF24L01 -> ESP32 (VSPI bawaan):
     GND  -> GND
     VCC  -> 3.3 V (JANGAN 5 V)
     CE   -> GPIO 4
     CSN  -> GPIO 5
     SCK  -> GPIO 18
     MOSI -> GPIO 23
     MISO -> GPIO 19
     IRQ  -> tidak dipakai

   Upload: Board "ESP32 Dev Module", kecepatan serial 921600.
   ===================================================================== */

#include <Arduino.h>
#include <SPI.h>
#include <RF24.h>
#include <stdarg.h>

/* ============================ KONFIGURASI ============================ */

#define FW_VERSION "1.0.0"

#define SERIAL_BAUD 921600

#define PIN_RADIO_CE   4
#define PIN_RADIO_CSN  5
#define PIN_RADIO_SCK  18
#define PIN_RADIO_MISO 19
#define PIN_RADIO_MOSI 23

#define RADIO_CHANNEL 100         // 2.500 GHz (di atas kanal WiFi 11)
#define RADIO_PA_LEVEL RF24_PA_HIGH
#define RADIO_DATA_RATE RF24_1MBPS

static const uint8_t ADDR_ROBOT[5] = {'K', 'I', 'R', 'A', '2'}; // gateway -> robot
static const uint8_t ADDR_GATEWAY[5] = {'K', 'I', 'R', 'A', '1'}; // robot -> gateway

// Batas pesan JSON (mapping maksimal 32 KB di backend).
#define RADIO_MAX_MSG 34000
#define SMALL_MSG_MAX 512
#define SMALL_QUEUE 8

// Fragmentasi NRF24: payload maksimal 32 byte.
#define FRAG_HEADER 4
#define FRAG_DATA (32 - FRAG_HEADER)
#define FRAG_START 0x01
#define FRAG_END 0x02

// Protokol serial biner dengan backend.
#define SERIAL_MAGIC0 'K'
#define SERIAL_MAGIC1 'R'
#define SERIAL_VERSION 1
#define SERIAL_FRAME_RADIO 1
#define SERIAL_FRAME_LOG 2

/* ============================== GLOBAL =============================== */

RF24 radio(PIN_RADIO_CE, PIN_RADIO_CSN);

struct SmallMsg {
  uint16_t len;
  uint8_t data[SMALL_MSG_MAX];
};

SmallMsg smallQ[SMALL_QUEUE];
uint8_t smallHead = 0;
uint8_t smallTail = 0;
uint8_t smallCount = 0;

// Hanya satu pesan besar (mapping) yang ditampung. Upload mapping baru
// saat transfer sebelumnya masih berjalan akan ditolak; jarang terjadi.
uint8_t bigBuf[RADIO_MAX_MSG];
uint16_t bigLen = 0;
bool bigReady = false;

// Pembacaan frame serial dari backend.
enum SerialState : uint8_t {
  SER_MAGIC0 = 0,
  SER_MAGIC1,
  SER_VERSION,
  SER_TYPE,
  SER_LEN0,
  SER_LEN1,
  SER_PAYLOAD,
  SER_SUM
};

SerialState serState = SER_MAGIC0;
uint8_t serType = 0;
uint16_t serLen = 0;
uint16_t serGot = 0;
uint8_t serSum = 0;
uint8_t *serTarget = nullptr;
int8_t serBigSlot = -1;
bool serDrop = false;

// Pengiriman radio (satu fragmen per loop supaya serial tetap terbaca).
bool txActive = false;
const uint8_t *txData = nullptr;
uint16_t txTotal = 0;
uint16_t txSent = 0;
uint16_t txSeq = 0;
uint8_t txMsgId = 0;
uint8_t txAttempts = 0;
uint32_t txRetryAt = 0;
bool txBig = false;

// Penerimaan pesan dari robot.
uint8_t radioRxBuf[RADIO_MAX_MSG];
uint16_t radioRxTotal = 0;
uint16_t radioRxLen = 0;
uint16_t radioRxExpect = 0;
uint8_t radioRxMsgId = 0;
bool radioRxActive = false;
uint32_t radioRxLast = 0;

bool radioReady = false;
uint32_t lastRadioRetry = 0;

/* =========================== PROTOTYPES ============================= */

bool initRadio();
void serialPoll();
void handleSerialFrame(uint8_t type, const uint8_t *data, uint16_t len);
void sendSerialFrame(uint8_t type, const uint8_t *data, uint16_t len);
void sendLog(const char *fmt, ...);
void radioPoll();
void handleRadioFragment(const uint8_t *pkt, uint8_t n);
void txStep();
void startTx(const uint8_t *data, uint16_t len, bool isBig);
void finishTx(bool ok);
void enqueueSmall(const uint8_t *data, uint16_t len);

/* ============================== SETUP =============================== */

void setup() {
  Serial.setRxBufferSize(8192);
  Serial.begin(SERIAL_BAUD);
  delay(200);

  pinMode(PIN_RADIO_CE, OUTPUT);
  pinMode(PIN_RADIO_CSN, OUTPUT);
  digitalWrite(PIN_RADIO_CE, LOW);
  digitalWrite(PIN_RADIO_CSN, HIGH);

  radioReady = initRadio();
  if (!radioReady) {
    sendLog("NRF24 tidak terdeteksi, periksa wiring 3.3V/SPI");
  } else {
    sendLog("Gateway radio siap (fw %s)", FW_VERSION);
  }
}

bool initRadio() {
  SPI.begin(PIN_RADIO_SCK, PIN_RADIO_MISO, PIN_RADIO_MOSI, PIN_RADIO_CSN);

  if (!radio.begin()) return false;

  radio.setChannel(RADIO_CHANNEL);
  radio.setDataRate(RADIO_DATA_RATE);
  radio.setPALevel(RADIO_PA_LEVEL);
  radio.setAutoAck(true);
  radio.setRetries(5, 15);
  radio.enableDynamicPayloads();
  radio.openWritingPipe(ADDR_ROBOT);
  radio.openReadingPipe(1, ADDR_GATEWAY);
  radio.startListening();
  return true;
}

/* =============================== LOOP =============================== */

void loop() {
  if (!radioReady) {
    if (millis() - lastRadioRetry > 3000) {
      lastRadioRetry = millis();
      radioReady = initRadio();
      if (radioReady) sendLog("NRF24 terdeteksi");
    }
    serialPoll();
    delay(2);
    return;
  }

  serialPoll();
  if (!txActive) radioPoll();
  txStep();
  delay(0);
}

/* ========================= PENERIMAAN RADIO ========================= */

void radioPoll() {
  uint8_t pkt[32];
  while (radio.available()) {
    uint8_t n = radio.getDynamicPayloadSize();
    if (n < FRAG_HEADER || n > 32) {
      radio.flush_rx();
      break;
    }
    radio.read(pkt, n);
    handleRadioFragment(pkt, n);
  }

  if (radioRxActive && millis() - radioRxLast > 3000) {
    radioRxActive = false; // pesan robot tidak selesai, buang
  }
}

void handleRadioFragment(const uint8_t *pkt, uint8_t n) {
  uint8_t id = pkt[0];
  uint16_t seq = (uint16_t)pkt[1] | ((uint16_t)pkt[2] << 8);
  uint8_t flags = pkt[3];
  uint8_t off = FRAG_HEADER;

  if (flags & FRAG_START) {
    if (n < FRAG_HEADER + 2) return;
    uint16_t total = (uint16_t)pkt[4] | ((uint16_t)pkt[5] << 8);
    if (total == 0 || total > RADIO_MAX_MSG) return;
    radioRxActive = true;
    radioRxMsgId = id;
    radioRxExpect = 1;
    radioRxTotal = total;
    radioRxLen = 0;
    off = FRAG_HEADER + 2;
  }

  if (!radioRxActive || id != radioRxMsgId || seq != radioRxExpect) return;

  uint16_t chunk = (uint16_t)(n - off);
  if ((uint32_t)radioRxLen + chunk > radioRxTotal) {
    radioRxActive = false;
    return;
  }
  memcpy(radioRxBuf + radioRxLen, pkt + off, chunk);
  radioRxLen += chunk;
  radioRxExpect++;
  radioRxLast = millis();

  if (flags & FRAG_END) {
    radioRxActive = false;
    if (radioRxLen == radioRxTotal) {
      sendSerialFrame(SERIAL_FRAME_RADIO, radioRxBuf, radioRxLen);
    }
  }
}

/* ============================ KIRIM RADIO =========================== */

void txStep() {
  if (!txActive) {
    if (radioRxActive) return; // jangan potong pesan robot yang sedang masuk

    if (bigReady) {
      startTx(bigBuf, bigLen, true);
      return;
    }
    if (smallCount > 0) {
      startTx(smallQ[smallHead].data, smallQ[smallHead].len, false);
    }
    return;
  }

  if ((int32_t)(millis() - txRetryAt) < 0) return;

  uint8_t pkt[32];
  uint8_t pos = FRAG_HEADER;
  pkt[0] = txMsgId;
  pkt[1] = (uint8_t)(txSeq & 0xff);
  pkt[2] = (uint8_t)(txSeq >> 8);
  pkt[3] = 0;

  if (txSeq == 0) {
    pkt[3] |= FRAG_START;
    pkt[4] = (uint8_t)(txTotal & 0xff);
    pkt[5] = (uint8_t)(txTotal >> 8);
    pos = FRAG_HEADER + 2;
  }

  uint16_t room = 32 - pos;
  uint16_t left = txTotal - txSent;
  uint16_t chunk = left < room ? left : room;
  if (chunk > 0) memcpy(pkt + pos, txData + txSent, chunk);
  txSent += chunk;
  if (txSent >= txTotal) pkt[3] |= FRAG_END;

  bool ok = radio.write(pkt, pos + chunk);
  if (!ok) {
    txAttempts++;
    uint8_t maxAttempts = txBig ? 3 : 6;
    if (txAttempts >= maxAttempts) {
      sendLog("TX radio gagal (%u byte), pesan dibuang", txTotal);
      finishTx(false);
    } else {
      txSeq = 0;
      txSent = 0;
      txRetryAt = millis() + (txBig ? 80 : 40);
    }
    return;
  }

  txSeq++;
  if (txSent >= txTotal) finishTx(true);
}

void startTx(const uint8_t *data, uint16_t len, bool isBig) {
  txData = data;
  txTotal = len;
  txSent = 0;
  txSeq = 0;
  txAttempts = 0;
  txBig = isBig;
  txMsgId++;
  txRetryAt = 0;
  txActive = true;
  radio.stopListening();
}

void finishTx(bool ok) {
  if (txBig) {
    bigReady = false;
  } else if (smallCount > 0) {
    // Baik berhasil maupun gagal, pesan terdepan keluar dari antrean.
    smallHead = (uint8_t)((smallHead + 1) % SMALL_QUEUE);
    smallCount--;
  }
  txActive = false;
  radio.startListening();
  if (!ok) {
    // biarkan radio kembali siap menerima
    delay(1);
  }
}

void enqueueSmall(const uint8_t *data, uint16_t len) {
  if (smallCount >= SMALL_QUEUE) {
    sendLog("antrean perintah penuh, pesan dibuang");
    return;
  }
  SmallMsg &m = smallQ[smallTail];
  m.len = len;
  memcpy(m.data, data, len);
  smallTail = (uint8_t)((smallTail + 1) % SMALL_QUEUE);
  smallCount++;
}

/* ======================= PROTOKOL SERIAL ============================ */

uint8_t frameChecksum(uint8_t type, const uint8_t *data, uint16_t len) {
  uint8_t sum = type;
  sum += (uint8_t)(len & 0xff);
  sum += (uint8_t)(len >> 8);
  for (uint16_t i = 0; i < len; i++) sum += data[i];
  return sum;
}

void sendSerialFrame(uint8_t type, const uint8_t *data, uint16_t len) {
  Serial.write((uint8_t)SERIAL_MAGIC0);
  Serial.write((uint8_t)SERIAL_MAGIC1);
  Serial.write((uint8_t)SERIAL_VERSION);
  Serial.write(type);
  Serial.write((uint8_t)(len & 0xff));
  Serial.write((uint8_t)(len >> 8));
  if (len > 0) Serial.write(data, len);
  Serial.write(frameChecksum(type, data, len));
}

void sendLog(const char *fmt, ...) {
  char msg[200];
  va_list ap;
  va_start(ap, fmt);
  vsnprintf(msg, sizeof(msg), fmt, ap);
  va_end(ap);
  sendSerialFrame(SERIAL_FRAME_LOG, (const uint8_t *)msg, (uint16_t)strlen(msg));
  Serial.flush();
}

void serialPoll() {
  while (Serial.available() > 0) {
    uint8_t b = (uint8_t)Serial.read();
    switch (serState) {
      case SER_MAGIC0:
        if (b == SERIAL_MAGIC0) serState = SER_MAGIC1;
        break;
      case SER_MAGIC1:
        serState = (b == SERIAL_MAGIC1) ? SER_VERSION : SER_MAGIC0;
        break;
      case SER_VERSION:
        serState = (b == SERIAL_VERSION) ? SER_TYPE : SER_MAGIC0;
        break;
      case SER_TYPE:
        serType = b;
        serSum = b;
        serState = SER_LEN0;
        break;
      case SER_LEN0:
        serLen = b;
        serSum += b;
        serState = SER_LEN1;
        break;
      case SER_LEN1:
        serLen |= ((uint16_t)b << 8);
        serSum += b;
        serGot = 0;
        serDrop = false;
        serBigSlot = -1;
        serTarget = nullptr;
        if (serLen == 0 || serLen > RADIO_MAX_MSG) {
          serState = SER_MAGIC0;
          break;
        }
        if (serLen > SMALL_MSG_MAX) {
          if (!bigReady && !txBig) {
            serBigSlot = 0;
            serTarget = bigBuf;
          } else {
            serDrop = true;
            sendLog("pesan besar sebelumnya belum selesai, frame dibuang");
          }
        } else {
          // Tampung dulu; baru disalin ke antrean setelah checksum valid.
          static uint8_t smallScratch[SMALL_MSG_MAX];
          serTarget = smallScratch;
        }
        serState = (serLen == 0) ? SER_SUM : SER_PAYLOAD;
        break;
      case SER_PAYLOAD:
        if (!serDrop) serTarget[serGot] = b;
        serSum += b;
        serGot++;
        if (serGot >= serLen) serState = SER_SUM;
        break;
      case SER_SUM:
        if (b == serSum && !serDrop) {
          if (serLen > SMALL_MSG_MAX) {
            bigLen = serLen;
            bigReady = true;
          } else {
            enqueueSmall(serTarget, serLen);
          }
        }
        serState = SER_MAGIC0;
        break;
      default:
        serState = SER_MAGIC0;
        break;
    }
  }
}
