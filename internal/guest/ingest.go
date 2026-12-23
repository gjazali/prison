package guest

import (
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

const (
	defaultIngestDir        = "/workspace"
	defaultIngestFilename   = "download"
	defaultMaxIngestBytes   = 8 << 30
	defaultMaxIngestEntries = 100_000
	maxFilenameBytes        = 255
	maxCommandStderrBytes   = 4096
	tarHeaderBytes          = 512
	tarEntryOverheadBytes   = 8192
	tarTrailerOverheadBytes = 64 * 1024
	ingestTempAttempts      = 16
)

type ingestOptions struct {
	Dir        string
	Filename   string
	NoExtract  bool
	Unwrap     bool
	MaxBytes   int64
	MaxEntries int
}

type ingestReport struct {
	Format    string `json:"format"`
	Entries   int    `json:"entries"`
	Bytes     int64  `json:"bytes"`
	Unwrapped bool   `json:"unwrapped,omitempty"`
}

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

func runIngest(arguments []string, stdin io.Reader,
	stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("ingest", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dir := flags.String("dir", defaultIngestDir,
		"destination directory for ingested files")
	filename := flags.String("filename", "",
		"suggested name for a downloaded file")
	noExtract := flags.Bool("no-extract", false,
		"save the input directly without extracting")
	unwrap := flags.Bool("unwrap", false,
		"strip a single top-level directory from archives")
	maxBytes := flags.Int64("max-bytes", defaultMaxIngestBytes,
		"maximum bytes written during ingestion")
	maxEntries := flags.Int("max-entries", defaultMaxIngestEntries,
		"maximum archive entries allowed")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() > 0 {
		fmt.Fprintln(stderr, "prison-guest: ingest takes no positional arguments")
		return 2
	}
	if *maxBytes <= 0 {
		fmt.Fprintln(stderr, "prison-guest: --max-bytes must be positive")
		return 2
	}
	if *maxEntries <= 0 {
		fmt.Fprintln(stderr, "prison-guest: --max-entries must be positive")
		return 2
	}
	report, err := ingest(stdin, ingestOptions{
		Dir:        *dir,
		Filename:   *filename,
		NoExtract:  *noExtract,
		Unwrap:     *unwrap,
		MaxBytes:   *maxBytes,
		MaxEntries: *maxEntries,
	})
	if err != nil {
		fmt.Fprintf(stderr, "prison-guest: ingest: %v\n", err)
		return 1
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		fmt.Fprintf(stderr, "prison-guest: ingest: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, string(encoded))
	return 0
}

func ingest(stdin io.Reader, options ingestOptions) (ingestReport, error) {
	if options.Dir == "" {
		options.Dir = defaultIngestDir
	}
	if options.MaxBytes < 0 {
		return ingestReport{}, fmt.Errorf("max-bytes must be positive")
	}
	if options.MaxBytes == 0 {
		options.MaxBytes = defaultMaxIngestBytes
	}
	if options.MaxEntries < 0 {
		return ingestReport{}, fmt.Errorf("max-entries must be positive")
	}
	if options.MaxEntries == 0 {
		options.MaxEntries = defaultMaxIngestEntries
	}

	destRoot, err := os.OpenRoot(options.Dir)
	if err != nil {
		return ingestReport{}, fmt.Errorf("open destination %s: %w",
			options.Dir, err)
	}
	defer destRoot.Close()

	filename := sanitizeFilename(options.Filename)
	stageFile, stageName, stageSize, err := stageInput(destRoot, stdin,
		options.MaxBytes)
	if err != nil {
		return ingestReport{}, err
	}
	stageLinked := true
	defer func() {
		_ = stageFile.Close()
		if stageLinked {
			_ = destRoot.Remove(stageName)
		}
	}()

	if options.NoExtract {
		if err := placeStagedFile(destRoot, stageFile, stageName, filename,
			&stageLinked); err != nil {
			return ingestReport{}, err
		}
		return ingestReport{Format: "file", Entries: 1, Bytes: stageSize}, nil
	}

	head, err := readFilePrefix(stageFile, tarHeaderBytes)
	if err != nil {
		return ingestReport{}, fmt.Errorf("read staged header: %w", err)
	}

	if isZipHeader(head) {
		unlinkStaged(destRoot, stageName, &stageLinked)
		return ingestZip(destRoot, stageFile, stageSize, options)
	}

	if kind := detectCompression(head); kind != compressionNone {
		unlinkStaged(destRoot, stageName, &stageLinked)
		return ingestCompressed(destRoot, stageFile, kind, filename, options)
	}

	if isUncompressedTar(stageFile, stageSize, head, filename) {
		unlinkStaged(destRoot, stageName, &stageLinked)
		if _, err := stageFile.Seek(0, io.SeekStart); err != nil {
			return ingestReport{}, fmt.Errorf("rewind staged archive: %w", err)
		}
		return ingestTar(destRoot, stageFile, "tar", options)
	}

	if err := placeStagedFile(destRoot, stageFile, stageName, filename,
		&stageLinked); err != nil {
		return ingestReport{}, err
	}
	return ingestReport{Format: "file", Entries: 1, Bytes: stageSize}, nil
}

func stageInput(root *os.Root, stdin io.Reader,
	maxBytes int64) (*os.File, string, int64, error) {
	file, name, err := createTempFile(root, ".prison-ingest-", ".tmp")
	if err != nil {
		return nil, "", 0, fmt.Errorf("create staging file: %w", err)
	}
	written, err := io.Copy(file, io.LimitReader(stdin, maxBytes+1))
	if err != nil {
		_ = file.Close()
		_ = root.Remove(name)
		return nil, "", 0, fmt.Errorf("read input stream: %w", err)
	}
	if written > maxBytes {
		_ = file.Close()
		_ = root.Remove(name)
		return nil, "", 0, fmt.Errorf("input exceeds limit of %d bytes",
			maxBytes)
	}
	return file, name, written, nil
}

func unlinkStaged(root *os.Root, stageName string, linked *bool) {
	// Unlink before extraction so the staging name leaves the directory while
	// the open file stays readable.
	if *linked {
		_ = root.Remove(stageName)
		*linked = false
	}
}

func placeStagedFile(root *os.Root, file *os.File,
	stageName, targetName string, linked *bool) error {
	if err := ensureDestinationAbsent(root, targetName); err != nil {
		return err
	}
	if err := file.Chmod(0o644); err != nil {
		return fmt.Errorf("set permissions on %q: %w", targetName, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close staged file: %w", err)
	}
	if err := root.Rename(stageName, targetName); err != nil {
		return fmt.Errorf("place %q: %w", targetName, err)
	}
	*linked = false
	return nil
}

func ingestCompressed(destRoot *os.Root, stageFile *os.File,
	kind compressionKind, filename string,
	options ingestOptions) (ingestReport, error) {
	if _, err := stageFile.Seek(0, io.SeekStart); err != nil {
		return ingestReport{}, fmt.Errorf("rewind staged file: %w", err)
	}
	decompressor, err := openDecompressor(stageFile, kind)
	if err != nil {
		return ingestReport{}, err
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
		return ingestReport{}, fmt.Errorf("decompress %s stream: %w",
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
		return ingestReport{}, err
	}
	return ingestReport{Format: kind.name(), Entries: 1, Bytes: written}, nil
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
	reader io.Reader
	limit  int64
	read   int64
	err    error
}

func (l *limitErrorReader) Read(p []byte) (int, error) {
	remaining := l.limit - l.read
	if remaining < 0 {
		return 0, l.err
	}
	if int64(len(p)) > remaining+1 {
		p = p[:remaining+1]
	}
	n, err := l.reader.Read(p)
	l.read += int64(n)
	if l.read > l.limit {
		return 0, l.err
	}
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

func sanitizeFilename(raw string) string {
	segments := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	if len(segments) == 0 {
		return defaultIngestFilename
	}
	base := segments[len(segments)-1]
	var builder strings.Builder
	for _, r := range base {
		if r < 0x20 || r == 0x7f {
			continue
		}
		builder.WriteRune(r)
	}
	cleaned := strings.TrimSpace(builder.String())
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return defaultIngestFilename
	}
	if len(cleaned) > maxFilenameBytes {
		cleaned = truncateUTF8(cleaned, maxFilenameBytes)
		if cleaned == "" || cleaned == "." || cleaned == ".." {
			return defaultIngestFilename
		}
	}
	return cleaned
}

func truncateUTF8(text string, maxBytes int) string {
	if len(text) <= maxBytes {
		return text
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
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
	const maxInt64 = 1<<63 - 1
	overhead := int64(maxEntries)*tarEntryOverheadBytes +
		tarTrailerOverheadBytes
	if overhead < 0 || maxBytes > maxInt64-overhead {
		return maxInt64
	}
	return maxBytes + overhead
}

func createTempFile(root *os.Root, prefix, suffix string) (*os.File, string,
	error) {
	for range ingestTempAttempts {
		token, err := randomHex(6)
		if err != nil {
			return nil, "", err
		}
		name := prefix + token + suffix
		file, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL,
			0o600)
		if err == nil {
			return file, name, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
	return nil, "", fmt.Errorf("cannot allocate unique staging file")
}

func createTempDir(root *os.Root, prefix string) (string, error) {
	for range ingestTempAttempts {
		token, err := randomHex(6)
		if err != nil {
			return "", err
		}
		name := prefix + token
		err = root.Mkdir(name, 0o700)
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("cannot allocate unique staging directory")
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
