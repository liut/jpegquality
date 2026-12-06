package jpegquality

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
)

// Errors
var (
	ErrInvalidJPEG  = errors.New("Invalid JPEG header")
	ErrWrongTable   = errors.New("ERROR: Wrong size for quantization table")
	ErrShortSegment = errors.New("short segment length")
	ErrShortDQT     = errors.New("DQT section too short")
)

// Fixed bug base on HuangYeWuDeng [ttys3/jpegquality](https://github.com/ttys3/jpegquality/commit/6176ce2bb32baad02c5b3dcd977dbc2eab406312)

// idct.go
const blockSize = 64 // A DCT block is 8x8.

type block [blockSize]int32

const (
	//from  /usr/lib/go/src/image/jpeg/reader.go
	dhtMarker = 0xc4 // Define Huffman Table.
	dqtMarker = 0xdb // Define Quantization Table.

	// Standalone markers carry no length field, so they can be skipped without
	// reading a segment body; libjpeg's read_markers treats them the same way.
	temMarker = 0x01 // TEM, temporary private use.
	rstMarker = 0xd0 // RST0, followed by RST1..RST7.
	soiMarker = 0xd8 // Start of image.
	eoiMarker = 0xd9 // End of image.

	maxTq = 3
)

var quant [maxTq + 1]block // Quantization tables, in zig-zag order.

// for the DQT marker -- start --
// Sample quantization tables from JPEG spec --- only needed for
// guesstimate of quality factor.  Note these are in zigzag order.

var stdLuminanceQuantTbl = [64]int{
	16, 11, 12, 14, 12, 10, 16, 14,
	13, 14, 18, 17, 16, 19, 24, 40,
	26, 24, 22, 22, 24, 49, 35, 37,
	29, 40, 58, 51, 61, 60, 57, 51,
	56, 55, 64, 72, 92, 78, 64, 68,
	87, 69, 55, 56, 80, 109, 81, 87,
	95, 98, 103, 104, 103, 62, 77, 113,
	121, 112, 100, 120, 92, 101, 103, 99,
}

var stdChrominanceQuantTbl = [64]int{
	17, 18, 18, 24, 21, 24, 47, 26,
	26, 47, 99, 66, 56, 66, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
	99, 99, 99, 99, 99, 99, 99, 99,
}

var deftabs = [2][64]int{
	stdLuminanceQuantTbl, stdChrominanceQuantTbl,
}

// for the DQT marker -- end --

// Qualitier ...
type Qualitier interface {
	Quality() int
}

type jpegReader struct {
	rs io.ReadSeeker
	q  int
}

// NewWithBytes ...
func NewWithBytes(buf []byte) (qr Qualitier, err error) {
	return New(bytes.NewReader(buf))
}

// New ...
func New(rs io.ReadSeeker) (qr Qualitier, err error) {
	jr := &jpegReader{rs: rs}
	_, err = jr.rs.Seek(0, 0)
	if err != nil {
		return
	}

	var (
		sign = make([]byte, 2)
	)
	_, err = jr.rs.Read(sign)
	if err != nil {
		slog.Info("read fail", "err", err)
		err = fmt.Errorf("%w: reading signature: %w", ErrInvalidJPEG, err)
		return
	}
	if sign[0] != 0xff || sign[1] != 0xd8 {
		err = ErrInvalidJPEG
		slog.Info("invaild jpeg", "sign", sign)
		return
	}

	jr.q, err = jr.readQuality()
	if err != nil {
		return
	}
	qr = jr
	return
}

// readQuality walks the marker segments until it finds the luminance
// quantization table. The marker scan resyncs byte by byte, so a segment whose
// length field is too short no longer hides the DQT (see readMarker). Two gaps
// remain there: a length field longer than the real payload seeks past the DQT
// and the scan runs into EOF, and garbage containing a marker byte that is
// followed by a plausible length field (say FF C4 and two nonzero bytes) is
// taken for a segment and skipped.
func (jr *jpegReader) readQuality() (q int, err error) {
	for {
		mark := jr.readMarker()
		if mark == 0 {
			err = ErrInvalidJPEG
			slog.Info("invaild jpeg", "mark", mark)
			return
		}
		// EOI here means the scan reached the end of the file without a DQT.
		if mark == 0xff00|eoiMarker {
			err = ErrInvalidJPEG
			slog.Info("invaild jpeg", "mark", mark, "reason", "EOI before quantization table")
			return
		}
		// A standalone marker has no length field: readQuality must not consume
		// two bytes as a length, or the scan loses sync with the stream.
		if isStandaloneMarker(mark) {
			slog.Debug("standalone marker", "mark", mark)
			continue
		}
		var (
			length, tableindex int
			sign               = make([]byte, 2)
			// qualityAvg    = make([]float64, 3)
		)
		_, err = jr.rs.Read(sign)
		if err != nil {
			slog.Info("read fail", "err", err)
			err = fmt.Errorf("%w: reading segment length: %w", ErrInvalidJPEG, err)
			return
		}

		length = int(sign[0])<<8 + int(sign[1]) - 2
		if length < 0 {
			err = ErrShortSegment
			return
		}

		if (mark & 0xff) != dqtMarker { // not a quantization table
			_, err = jr.rs.Seek(int64(length), 1)
			if err != nil {
				slog.Info("seek fail", "err", err)
				err = fmt.Errorf("%w: skipping segment: %w", ErrInvalidJPEG, err)
				return
			}
			continue
		}

		if length%65 != 0 {
			slog.Warn("Wrong size for quantization table", "length", length)
			err = ErrWrongTable
			return
		}

		slog.Debug("Quantization table", "length", length)

		var tabuf = make([]byte, length)
		var n int
		n, err = jr.rs.Read(tabuf)
		if err != nil {
			slog.Info("read fail", "err", err)
			err = fmt.Errorf("%w: reading quantization table: %w", ErrInvalidJPEG, err)
			return
		}
		slog.Debug("read", "bytes", n)

		allones := 1
		var cumsf, cumsf2 float64
		buf := tabuf[0:n]

		var reftable [64]int

		a := 0
		for a < n {
			tableindex = int(tabuf[a] & 0x0f)
			a++
			//precision: (c>>4) ? 16 : 8
			precision := 8
			if int8(buf[0])>>4 != 0 {
				precision = 16
			}
			slog.Debug("DQT: table", "index", tableindex,
				"name", getTableName(tableindex), "precision", precision)

			if tableindex < 2 {
				reftable = deftabs[tableindex]
			}
			// Read in the table, compute statistics relative to reference table
			if a+64 > n {
				slog.Info("short DQT", "a", a)
				err = ErrShortDQT
				return
			}
			for coefindex := 0; coefindex < 64 && a < n; coefindex++ {
				var val int

				if tableindex>>4 != 0 {
					temp := int(buf[a])
					a++
					temp *= 256
					val = int(buf[a]) + temp
					a++
				} else {
					val = int(buf[a])
					a++
				}

				// scaling factor in percent
				x := 100.0 * float64(val) / float64(reftable[coefindex])
				cumsf += x
				cumsf2 += x * x
				// separate check for all-ones table (Q 100)
				if val != 1 {
					allones = 0
				}
			}

			if 0 != len(reftable) { // terse output includes quality
				var qual float64
				cumsf /= 64.0 // mean scale factor
				cumsf2 /= 64.0
				//var2 = cumsf2 - (cumsf * cumsf); // variance
				if allones == 1 { // special case for all-ones table
					qual = 100.0
				} else if cumsf <= 100.0 {
					qual = (200.0 - cumsf) / 2.0
				} else {
					qual = 5000.0 / cumsf
				}
				slog.Debug("tbl", "index", tableindex, "cumsf", cumsf, "cumsf2", cumsf2, "qual", qual)

				if tableindex == 0 {
					q = (int)(qual + 0.5)
					slog.Debug("aver_quality", "q", q)
					return
				}
			}
		}

	}
}

func getTableName(index int) string {
	if index > 0 {
		return "chrominance"
	}
	return "luminance"
}

func (jr *jpegReader) readMarker() int {
	var b [1]byte
	// Skip garbage and fill bytes with the same rules as libjpeg's next_marker.
	for {
		// Discard bytes up to the next 0xFF.
		for b[0] != 0xff {
			if _, err := io.ReadFull(jr.rs, b[:]); err != nil {
				return 0
			}
		}
		// Skip any run of 0xFF fill bytes.
		for b[0] == 0xff {
			if _, err := io.ReadFull(jr.rs, b[:]); err != nil {
				return 0
			}
		}
		// 0xFF00 is a stuffed byte, not a marker; resume scanning.
		if b[0] == 0x00 {
			continue
		}
		return 0xff<<8 | int(b[0])
	}
}

// isStandaloneMarker reports whether mark carries no length field. RST0..RST7
// and TEM can legally appear where a segment marker is expected, for instance
// when a reseek lands inside garbage, and SOI may repeat before the frame
// header; none of them may be followed by a length read.
func isStandaloneMarker(mark int) bool {
	c := mark & 0xff
	return mark == 0xff00|temMarker || mark == 0xff00|soiMarker ||
		(c >= rstMarker && c <= rstMarker+7)
}

func (jr *jpegReader) Quality() int {
	return jr.q
}
