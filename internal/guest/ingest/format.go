package ingest

import (
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"prison/internal/machine"
)

const (
	maxCommandStderrBytes   = 4096
	tarHeaderBytes          = 512
	tarEntryOverheadBytes   = 8192
	tarTrailerOverheadBytes = 64 * 1024
)

type compressionKind int

const (
	compressionNone compressionKind = iota
	compressionGzip
	compressionBzip2
	compressionXZ
	compressionZstd
)

func (k compressionKind) name() string {
	switch k {
	case compressionGzip:
		return "gz"
	case compressionBzip2:
		return "bz2"
	case compressionXZ:
		return "xz"
	case compressionZstd:
		return "zst"
	default:
		return ""
	}
}

func (k compressionKind) suffixes() []string {
	switch k {
	case compressionGzip:
		return []string{".gz"}
	case compressionBzip2:
		return []string{".bz2"}
	case compressionXZ:
		return []string{".xz"}
	case compressionZstd:
		return []string{".zst", ".zstd"}
	default:
		return nil
	}
}

func ingestCompressed(destRoot *os.Root, stageFile *os.File,
	kind compressionKind, filename string,
	options Options) (machine.IngestResult, error) {
	if _, err := stageFile.Seek(0, io.SeekStart); err != nil {
		return machine.IngestResult{}, fmt.Errorf("rewind staged file: %w", err)
	}
	decompressor, err := openDecompressor(stageFile, kind)
	if err != nil {
		return machine.IngestResult{}, err
	}
	decompressorClosed := false
	closeDecompressor := func() error {
		if decompressorClosed {
			return nil
		}
		decompressorClosed = true
		if err := decompressor.Close(); err != nil {
			return fmt.Errorf("close %s stream: %w", kind.name(), err)
		}
		return nil
	}
	defer func() {
		_ = closeDecompressor()
	}()

	head := make([]byte, tarHeaderBytes)
	n, err := io.ReadFull(decompressor, head)
	if err != nil && !errors.Is(err, io.EOF) &&
		!errors.Is(err, io.ErrUnexpectedEOF) {
		return machine.IngestResult{}, fmt.Errorf("decompress %s stream: %w",
			kind.name(), err)
	}
	head = head[:n]
	stream := io.MultiReader(bytes.NewReader(head), decompressor)

	if isTarStream(head, hasTarExtension(filename)) {
		limit := tarStreamLimit(options.MaxBytes, options.MaxEntries)
		limited := &limitErrorReader{
			reader: stream,
			limit:  limit,
			err: fmt.Errorf("decompressed stream exceeds limit of %d bytes",
				limit),
		}
		return ingestArchive(destRoot, "tar."+kind.name(), options,
			func(extractor *archiveExtractor) error {
				if err := extractor.extractTar(limited); err != nil {
					return err
				}
				// Drain trailing tar padding so the decompressor reads the
				// full stream checksum.
				if _, err := io.Copy(io.Discard, limited); err != nil {
					return fmt.Errorf("finish %s stream: %w", kind.name(), err)
				}
				return closeDecompressor()
			})
	}

	outName := stripCompressionExtension(filename, kind)
	written, err := ingestSingleFileStream(destRoot, stream, outName,
		options.MaxBytes, closeDecompressor)
	if err != nil {
		return machine.IngestResult{}, err
	}
	return machine.IngestResult{
		Format:  kind.name(),
		Entries: 1,
		Bytes:   written,
	}, nil
}

func openDecompressor(stageFile *os.File,
	kind compressionKind) (io.ReadCloser, error) {
	switch kind {
	case compressionGzip:
		reader, err := gzip.NewReader(stageFile)
		if err != nil {
			return nil, fmt.Errorf("open gzip stream: %w", err)
		}
		return reader, nil
	case compressionBzip2:
		return io.NopCloser(bzip2.NewReader(stageFile)), nil
	case compressionXZ:
		return startCommandDecompressor(stageFile, "xz", "-dc",
			"--memlimit-decompress=256MiB")
	case compressionZstd:
		return startCommandDecompressor(stageFile, "zstd", "-dc",
			"--memory=256MB")
	default:
		return nil, fmt.Errorf("unsupported compression format")
	}
}

type cappedStderrBuffer struct {
	buffer bytes.Buffer
}

func (b *cappedStderrBuffer) Write(data []byte) (int, error) {
	room := max(maxCommandStderrBytes-b.buffer.Len(), 0)
	if room > 0 {
		b.buffer.Write(data[:min(len(data), room)])
	}
	return len(data), nil
}

type commandDecompressor struct {
	name     string
	cancel   context.CancelFunc
	cmd      *exec.Cmd
	stdout   io.ReadCloser
	stderr   *cappedStderrBuffer
	waitOnce sync.Once
	waitErr  error
	finished atomic.Bool
}

func startCommandDecompressor(input *os.File, name string,
	args ...string) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = input
	stderr := &cappedStderrBuffer{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("pipe %s output: %w", name, err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	return &commandDecompressor{
		name:   name,
		cancel: cancel,
		cmd:    cmd,
		stdout: stdout,
		stderr: stderr,
	}, nil
}

func (d *commandDecompressor) wait() error {
	d.waitOnce.Do(func() {
		err := d.cmd.Wait()
		if err != nil {
			detail := strings.TrimSpace(d.stderr.buffer.String())
			if detail != "" {
				d.waitErr = fmt.Errorf("%s failed: %s: %w", d.name, detail, err)
			} else {
				d.waitErr = fmt.Errorf("%s failed: %w", d.name, err)
			}
		}
	})
	return d.waitErr
}

func (d *commandDecompressor) Read(p []byte) (int, error) {
	if d.finished.Load() {
		if waitErr := d.wait(); waitErr != nil {
			return 0, waitErr
		}
		return 0, io.EOF
	}
	n, err := d.stdout.Read(p)
	if errors.Is(err, io.EOF) {
		d.finished.Store(true)
		if waitErr := d.wait(); waitErr != nil {
			return n, waitErr
		}
	}
	return n, err
}

func (d *commandDecompressor) Close() error {
	if !d.finished.Load() {
		d.cancel()
		_ = d.wait()
		return nil
	}
	d.cancel()
	return d.wait()
}

type limitErrorReader struct {
	reader   io.Reader
	limit    int64
	read     int64
	exceeded bool
	err      error
}

func (l *limitErrorReader) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, l.err
	}
	remaining := l.limit - l.read
	if remaining < 0 {
		l.exceeded = true
		return 0, l.err
	}
	if remaining < math.MaxInt64 && int64(len(p)) > remaining+1 {
		p = p[:remaining+1]
	}
	n, err := l.reader.Read(p)
	if int64(n) > remaining {
		l.exceeded = true
		return 0, l.err
	}
	l.read += int64(n)
	return n, err
}

func readFilePrefix(file *os.File, count int) ([]byte, error) {
	buf := make([]byte, count)
	n, err := file.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

func detectCompression(head []byte) compressionKind {
	if len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b {
		return compressionGzip
	}
	if len(head) >= 4 && head[0] == 'B' && head[1] == 'Z' && head[2] == 'h' &&
		head[3] >= '1' && head[3] <= '9' {
		return compressionBzip2
	}
	if len(head) >= 6 && bytes.Equal(head[:6],
		[]byte{0xfd, 0x37, 0x7a, 0x58, 0x5a, 0x00}) {
		return compressionXZ
	}
	if len(head) >= 4 && bytes.Equal(head[:4],
		[]byte{0x28, 0xb5, 0x2f, 0xfd}) {
		return compressionZstd
	}
	return compressionNone
}

func isZipHeader(head []byte) bool {
	if len(head) < 4 {
		return false
	}
	return bytes.Equal(head[:4], []byte{0x50, 0x4b, 0x03, 0x04}) ||
		bytes.Equal(head[:4], []byte{0x50, 0x4b, 0x05, 0x06}) ||
		bytes.Equal(head[:4], []byte{0x50, 0x4b, 0x07, 0x08})
}

func hasUstarMagic(head []byte) bool {
	if len(head) < 263 {
		return false
	}
	magic := head[257:263]
	return bytes.Equal(magic, []byte("ustar\x00")) ||
		bytes.Equal(magic, []byte("ustar "))
}

func hasValidTarChecksum(head []byte) bool {
	if len(head) < tarHeaderBytes || head[0] == 0 {
		return false
	}
	field := strings.Trim(string(head[148:156]), " \x00")
	if field == "" {
		return false
	}
	want, err := strconv.ParseInt(field, 8, 64)
	if err != nil {
		return false
	}
	var unsignedSum, signedSum int64
	for index := 0; index < tarHeaderBytes; index++ {
		value := head[index]
		if index >= 148 && index < 156 {
			value = ' '
		}
		unsignedSum += int64(value)
		signedSum += int64(int8(value))
	}
	return want == unsignedSum || want == signedSum
}

func isAllZeroBytes(data []byte) bool {
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

func isUncompressedTar(file *os.File, size int64, head []byte,
	filename string) bool {
	if hasUstarMagic(head) {
		return true
	}
	if !hasPlainTarExtension(filename) {
		return false
	}
	if hasValidTarChecksum(head) {
		return true
	}
	return isEmptyZeroTar(file, size)
}

func isEmptyZeroTar(file *os.File, size int64) bool {
	if size < 2*tarHeaderBytes || size%tarHeaderBytes != 0 || size > 64*1024 {
		return false
	}
	data := make([]byte, size)
	if _, err := file.ReadAt(data, 0); err != nil {
		return false
	}
	return isAllZeroBytes(data)
}

func isTarStream(head []byte, expectTar bool) bool {
	if hasUstarMagic(head) {
		return true
	}
	if !expectTar {
		return false
	}
	if len(head) == 0 {
		return true
	}
	if len(head) >= tarHeaderBytes && isAllZeroBytes(head[:tarHeaderBytes]) {
		return true
	}
	return hasValidTarChecksum(head)
}

func hasTarExtension(filename string) bool {
	lower := strings.ToLower(filename)
	for _, suffix := range []string{
		".tar", ".tar.gz", ".tgz", ".crate",
		".tar.bz2", ".tbz2", ".tbz",
		".tar.xz", ".txz",
		".tar.zst", ".tar.zstd", ".tzst",
	} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

func hasPlainTarExtension(filename string) bool {
	return strings.HasSuffix(strings.ToLower(filename), ".tar")
}

func stripCompressionExtension(filename string, kind compressionKind) string {
	lower := strings.ToLower(filename)
	for _, suffix := range kind.suffixes() {
		if strings.HasSuffix(lower, suffix) {
			stem := filename[:len(filename)-len(suffix)]
			if stem == "" || stem == "." || stem == ".." {
				return defaultIngestFilename
			}
			return sanitizeFilename(stem)
		}
	}
	return filename
}

func tarStreamLimit(maxBytes int64, maxEntries int) int64 {
	if maxEntries < 0 ||
		int64(maxEntries) > (maxAllowedIngestBytes-tarTrailerOverheadBytes)/
			tarEntryOverheadBytes {
		return maxAllowedIngestBytes
	}
	overhead := int64(maxEntries)*tarEntryOverheadBytes +
		tarTrailerOverheadBytes
	if maxBytes > maxAllowedIngestBytes-overhead {
		return maxAllowedIngestBytes
	}
	return maxBytes + overhead
}
