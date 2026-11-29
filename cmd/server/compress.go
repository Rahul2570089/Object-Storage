package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const compressionZstd = "zstd"

type StorageOptions struct {
	Compression bool
	ZstdLevel   zstd.EncoderLevel
}

func DefaultOptions() StorageOptions {
	return StorageOptions{Compression: true, ZstdLevel: zstd.SpeedDefault}
}

func ParseStorageOptions(mode, level string) (StorageOptions, error) {
	opts := DefaultOptions()
	switch strings.ToLower(mode) {
	case "zstd":
		opts.Compression = true
	case "none", "off":
		opts.Compression = false
	default:
		return opts, fmt.Errorf("unknown compression %q (want zstd or none)", mode)
	}
	switch strings.ToLower(level) {
	case "fastest":
		opts.ZstdLevel = zstd.SpeedFastest
	case "", "default":
		opts.ZstdLevel = zstd.SpeedDefault
	case "better":
		opts.ZstdLevel = zstd.SpeedBetterCompression
	case "best":
		opts.ZstdLevel = zstd.SpeedBestCompression
	default:
		return opts, fmt.Errorf("unknown zstd level %q (want fastest, default, better or best)", level)
	}
	return opts, nil
}

// deciding whether to compress

// sampleSize is how much of the start of an upload is inspected.
const sampleSize = 64 << 10

var incompressibleExt = map[string]bool{
	".gz": true, ".tgz": true, ".zst": true, ".bz2": true, ".xz": true, ".zip": true,
	".7z": true, ".rar": true, ".lz4": true, ".br": true, ".jar": true,
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true,
	".mp3": true, ".mp4": true, ".mkv": true, ".mov": true, ".avi": true,
	".flac": true, ".ogg": true, ".pdf": true,
}

var compressedMagic = [][]byte{
	{0x1f, 0x8b},                       // gzip
	{0x28, 0xb5, 0x2f, 0xfd},           // zstd
	{'P', 'K', 0x03, 0x04},             // zip, jar, docx, ...
	{0xfd, '7', 'z', 'X', 'Z', 0x00},   // xz
	{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}, // 7z
	{0x04, 0x22, 0x4d, 0x18},           // lz4
	{0x89, 'P', 'N', 'G'},              // png
	{0xff, 0xd8, 0xff},                 // jpeg
	{'G', 'I', 'F', '8'},               // gif
}

func hasCompressedMagic(head []byte) bool {
	for _, m := range compressedMagic {
		if bytes.HasPrefix(head, m) {
			return true
		}
	}
	// bzip2: "BZh" plus a block-size digit
	return len(head) >= 4 && head[0] == 'B' && head[1] == 'Z' && head[2] == 'h' && head[3] >= '1' && head[3] <= '9'
}

var (
	probeOnce sync.Once
	probeEnc  *zstd.Encoder
)

// looksIncompressible compresses the sample with the fastest level and reports
// whether that saved less than 10%. This catches encrypted data, parquet,
// compressed formats without a telltale extension or magic, and so on.
func looksIncompressible(sample []byte) bool {
	if len(sample) < 1024 {
		return false // too small to judge; compressing it costs nothing
	}
	probeOnce.Do(func() {
		probeEnc, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	})
	if probeEnc == nil {
		return false
	}
	out := probeEnc.EncodeAll(sample, nil) // safe for concurrent use
	return len(out)*10 > len(sample)*9
}

// shouldCompress decides from the declared type, the key's extension, magic
// bytes and a trial compression of the first bytes. The decision is stored in
// the object's metadata, so reads never have to guess.
func shouldCompress(contentType, key string, head []byte) bool {
	if len(head) == 0 {
		return false
	}
	if incompressibleExt[strings.ToLower(path.Ext(key))] {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.Index(ct, ";"); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch {
	case strings.HasPrefix(ct, "video/"), strings.HasPrefix(ct, "audio/"):
		return false
	case strings.HasPrefix(ct, "image/") && ct != "image/svg+xml" && ct != "image/bmp":
		return false
	}
	switch ct {
	case "application/gzip", "application/x-gzip", "application/zip", "application/zstd",
		"application/x-bzip2", "application/x-xz", "application/x-7z-compressed",
		"application/vnd.rar", "application/pdf":
		return false
	}
	if hasCompressedMagic(head) {
		return false
	}
	return !looksIncompressible(head)
}

// zstdReadSeeker presents a zstd-compressed file as its original bytes, so
// http.ServeContent can serve it, including Range and HEAD requests.
//
// zstd streams can't be seeked, so Seek only records the wanted position. The
// next Read moves the decoder there: forward by discarding bytes, backward by
// restarting from the beginning of the file. That keeps the Seek(0, SeekEnd)
// that ServeContent uses to learn the size free, and makes a Range read cost
// O(offset). Fine for a cold tier; chunked frames would be the upgrade.
type zstdReadSeeker struct {
	f    *os.File
	dec  *zstd.Decoder
	size int64 // original (decompressed) size, from metadata
	pos  int64 // where the caller thinks we are
	dpos int64 // where the decoder actually is
}

func newZstdReadSeeker(f *os.File, size int64) *zstdReadSeeker {
	return &zstdReadSeeker{f: f, size: size}
}

func (z *zstdReadSeeker) fail(err error) error {
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	checksumFailures.WithLabelValues("decode").Inc()
	return fmt.Errorf("%w: %v", ErrCorrupt, err)
}

func (z *zstdReadSeeker) catchUp() error {
	if z.dec == nil {
		dec, err := zstd.NewReader(z.f, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return err
		}
		z.dec, z.dpos = dec, 0
	}
	if z.pos < z.dpos { // going backwards: start over
		if _, err := z.f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := z.dec.Reset(z.f); err != nil {
			return err
		}
		z.dpos = 0
	}
	if z.pos > z.dpos {
		n, err := io.CopyN(io.Discard, z.dec, z.pos-z.dpos)
		z.dpos += n
		if err != nil {
			return err
		}
	}
	return nil
}

func (z *zstdReadSeeker) Read(p []byte) (int, error) {
	if z.pos >= z.size {
		return 0, io.EOF
	}
	if rest := z.size - z.pos; int64(len(p)) > rest {
		p = p[:rest]
	}
	if err := z.catchUp(); err != nil {
		return 0, z.fail(err)
	}
	n, err := z.dec.Read(p)
	z.pos += int64(n)
	z.dpos += int64(n)
	switch {
	case err == nil:
		return n, nil
	case errors.Is(err, io.EOF):
		if z.pos < z.size { // stream ended before the recorded size
			return n, z.fail(io.ErrUnexpectedEOF)
		}
		return n, nil
	default:
		return n, z.fail(err)
	}
}

func (z *zstdReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = z.pos + offset
	case io.SeekEnd:
		abs = z.size + offset
	default:
		return 0, errors.New("zstdReadSeeker: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("zstdReadSeeker: negative position")
	}
	z.pos = abs
	return abs, nil
}

func (z *zstdReadSeeker) Close() error {
	if z.dec != nil {
		z.dec.Close()
	}
	return z.f.Close()
}
