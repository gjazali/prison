// Package ingest stages and extracts streams safely inside a destination root.
package ingest

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"unicode/utf8"

	"prison/internal/machine"
	"prison/internal/unixrpc"
)

const (
	defaultIngestDir        = "/workspace"
	defaultIngestFilename   = "download"
	defaultMaxIngestBytes   = 8 << 30
	maxAllowedIngestBytes   = math.MaxInt64 - 1
	defaultMaxIngestEntries = 100_000
	maxFilenameBytes        = 255
	ingestTempAttempts      = 16
)

type Options struct {
	Dir        string
	Filename   string
	NoExtract  bool
	Unwrap     bool
	MaxBytes   int64
	MaxEntries int
}

func Run(arguments []string, stdin io.Reader,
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
	report, err := Ingest(stdin, Options{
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
	if err := unixrpc.WriteJSONLine(stdout, report); err != nil {
		fmt.Fprintf(stderr, "prison-guest: ingest: %v\n", err)
		return 1
	}
	return 0
}

func Ingest(stdin io.Reader, options Options) (machine.IngestResult, error) {
	if options.Dir == "" {
		options.Dir = defaultIngestDir
	}
	if options.MaxBytes < 0 {
		return machine.IngestResult{}, fmt.Errorf("max-bytes must be positive")
	}
	if options.MaxBytes == 0 {
		options.MaxBytes = defaultMaxIngestBytes
	}
	if options.MaxBytes > maxAllowedIngestBytes {
		options.MaxBytes = maxAllowedIngestBytes
	}
	if options.MaxEntries < 0 {
		return machine.IngestResult{}, fmt.Errorf("max-entries must be positive")
	}
	if options.MaxEntries == 0 {
		options.MaxEntries = defaultMaxIngestEntries
	}

	destRoot, err := os.OpenRoot(options.Dir)
	if err != nil {
		return machine.IngestResult{}, fmt.Errorf("open destination %s: %w",
			options.Dir, err)
	}
	defer destRoot.Close()

	filename := sanitizeFilename(options.Filename)
	stageFile, stageName, stageSize, err := stageInput(destRoot, stdin,
		options.MaxBytes)
	if err != nil {
		return machine.IngestResult{}, err
	}
	stageLinked := true
	defer func() {
		_ = stageFile.Close()
		if stageLinked {
			_ = destRoot.Remove(stageName)
		}
	}()

	if !options.NoExtract {
		head, err := readFilePrefix(stageFile, tarHeaderBytes)
		if err != nil {
			return machine.IngestResult{}, fmt.Errorf("read staged header: %w", err)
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
				return machine.IngestResult{}, fmt.Errorf(
					"rewind staged archive: %w", err)
			}
			return ingestTar(destRoot, stageFile, "tar", options)
		}
	}

	if err := placeStagedFile(destRoot, stageFile, stageName, filename,
		&stageLinked); err != nil {
		return machine.IngestResult{}, err
	}
	return machine.IngestResult{
		Format:  "file",
		Entries: 1,
		Bytes:   stageSize,
	}, nil
}

func stageInput(root *os.Root, stdin io.Reader,
	maxBytes int64) (*os.File, string, int64, error) {
	file, name, err := createTempFile(root, ".prison-ingest-", ".tmp")
	if err != nil {
		return nil, "", 0, fmt.Errorf("create staging file: %w", err)
	}
	written, err := io.Copy(file,
		io.LimitReader(stdin, limitPlusOne(maxBytes)))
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

func ingestSingleFileStream(destRoot *os.Root, reader io.Reader,
	targetName string, maxBytes int64, finish func() error) (int64, error) {
	if err := ensureDestinationAbsent(destRoot, targetName); err != nil {
		return 0, err
	}
	workDir, err := createTempDir(destRoot, ".prison-ingest-work-")
	if err != nil {
		return 0, fmt.Errorf("create extraction directory: %w", err)
	}
	defer removeAllWritable(destRoot, workDir)

	workRoot, err := destRoot.OpenRoot(workDir)
	if err != nil {
		return 0, fmt.Errorf("open extraction directory: %w", err)
	}
	file, err := workRoot.OpenFile(targetName,
		os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		_ = workRoot.Close()
		return 0, fmt.Errorf("create %q: %w", targetName, err)
	}
	written, copyErr := io.Copy(file,
		io.LimitReader(reader, limitPlusOne(maxBytes)))
	closeErr := file.Close()
	_ = workRoot.Close()
	if copyErr != nil {
		return 0, fmt.Errorf("decompress %q: %w", targetName, copyErr)
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close %q: %w", targetName, closeErr)
	}
	if written > maxBytes {
		return 0, fmt.Errorf("decompressed file exceeds limit of %d bytes",
			maxBytes)
	}
	if finish != nil {
		if err := finish(); err != nil {
			return 0, err
		}
	}
	if err := destRoot.Rename(workDir+"/"+targetName, targetName); err != nil {
		return 0, fmt.Errorf("place %q: %w", targetName, err)
	}
	return written, nil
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

func ensureDestinationAbsent(root *os.Root, name string) error {
	if _, err := root.Lstat(name); err == nil {
		return fmt.Errorf("destination %q exists", name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat destination %q: %w", name, err)
	}
	return nil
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

func limitPlusOne(limit int64) int64 {
	if limit == math.MaxInt64 {
		return math.MaxInt64
	}
	return limit + 1
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
