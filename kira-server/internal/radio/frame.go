// Package radio menjembatani backend KIRA dengan robot lewat gateway
// NRF24L01 yang terhubung ke server via USB serial.
//
// Protokol serial bersifat biner dan panjangnya eksplisit (bukan per-baris)
// karena pesan mapping bisa berisi newline dan mencapai puluhan kilobyte.
package radio

import (
	"bufio"
	"errors"
	"io"
)

const (
	frameMagic0  = 'K'
	frameMagic1  = 'R'
	frameVersion = 1

	// FrameRadio berisi satu pesan JSON utuh untuk/ dari robot.
	FrameRadio = 1
	// FrameLog berisi teks log dari gateway (ditulis ke log server).
	FrameLog = 2

	maxFramePayload = 64 * 1024
)

// ErrFrameTooLarge dikembalikan bila panjang frame melebihi batas aman.
var ErrFrameTooLarge = errors.New("frame radio terlalu besar")

// checksum menjumlahkan tipe, panjang, dan isi frame dengan overflow uint8.
func checksum(typ byte, payload []byte) byte {
	sum := typ
	sum += byte(len(payload) & 0xff)
	sum += byte(len(payload) >> 8)
	for _, b := range payload {
		sum += b
	}
	return sum
}

// WriteFrame menulis satu frame ke gateway.
func WriteFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > maxFramePayload {
		return ErrFrameTooLarge
	}
	buf := make([]byte, 0, 7+len(payload))
	buf = append(buf,
		frameMagic0, frameMagic1, frameVersion, typ,
		byte(len(payload)), byte(len(payload)>>8),
	)
	buf = append(buf, payload...)
	buf = append(buf, checksum(typ, payload))
	_, err := w.Write(buf)
	return err
}

// FrameReader membaca frame dari gateway dan otomatis mencari magic byte
// kembali bila ada sampah (mis. log boot ESP32 saat gateway baru di-reset).
type FrameReader struct {
	r *bufio.Reader
}

func NewFrameReader(r io.Reader) *FrameReader {
	return &FrameReader{r: bufio.NewReaderSize(r, 64*1024)}
}

// Read mengembalikan satu frame. Error hanya berasal dari I/O; frame rusak
// dilewati supaya satu byte sampah tidak memutus koneksi.
func (fr *FrameReader) Read() (byte, []byte, error) {
	for {
		hdr, err := fr.r.Peek(6)
		if err != nil {
			return 0, nil, err
		}
		if hdr[0] != frameMagic0 || hdr[1] != frameMagic1 || hdr[2] != frameVersion {
			// Bukan awal frame: buang satu byte lalu cari lagi.
			if _, err := fr.r.Discard(1); err != nil {
				return 0, nil, err
			}
			continue
		}

		n := int(hdr[4]) | int(hdr[5])<<8
		if n > maxFramePayload {
			if _, err := fr.r.Discard(1); err != nil {
				return 0, nil, err
			}
			continue
		}
		if _, err := fr.r.Discard(6); err != nil {
			return 0, nil, err
		}

		payload := make([]byte, n)
		if _, err := io.ReadFull(fr.r, payload); err != nil {
			return 0, nil, err
		}
		sum, err := fr.r.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		if sum != checksum(hdr[3], payload) {
			continue // checksum salah, buang frame ini
		}
		return hdr[3], payload, nil
	}
}
