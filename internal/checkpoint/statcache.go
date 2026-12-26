package checkpoint

import (
	"bufio"
	"cmp"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"prison/internal/atomicfile"
)

const (
	statCacheFile       = "statcache"
	statCacheHeader     = "#statcache1"
	statCacheRacyMargin = int64(2 * time.Second)
)

type statCacheEntry struct {
	path      string
	mode      os.FileMode
	size      int64
	modNano   int64
	ctimeNano int64
	dev       uint64
	ino       uint64
	digest    string
}

type statCache struct {
	writtenNano int64
	entries     map[string]statCacheEntry
}

func (store *Store) loadStatCache() *statCache {
	path := filepath.Join(store.Dir, statCacheFile)
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	if !scanner.Scan() {
		return nil
	}
	header := strings.TrimSuffix(scanner.Text(), "\r")
	prefix, stampText, ok := strings.Cut(header, "\t")
	if !ok || prefix != statCacheHeader {
		return nil
	}
	writtenNano, err := strconv.ParseInt(stampText, 10, 64)
	if err != nil || writtenNano <= 0 {
		return nil
	}

	entries := make(map[string]statCacheEntry)
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		entry, ok := parseStatCacheLine(line)
		if !ok {
			return nil
		}
		entries[entry.path] = entry
	}
	if scanner.Err() != nil {
		return nil
	}
	return &statCache{writtenNano: writtenNano, entries: entries}
}

func parseStatCacheLine(line string) (statCacheEntry, bool) {
	fields := strings.SplitN(line, "\t", 8)
	if len(fields) != 8 {
		return statCacheEntry{}, false
	}
	modeVal, err1 := strconv.ParseUint(fields[0], 10, 32)
	size, err2 := strconv.ParseInt(fields[1], 10, 64)
	modNano, err3 := strconv.ParseInt(fields[2], 10, 64)
	ctimeNano, err4 := strconv.ParseInt(fields[3], 10, 64)
	dev, err5 := strconv.ParseUint(fields[4], 10, 64)
	ino, err6 := strconv.ParseUint(fields[5], 10, 64)
	digest := fields[6]
	relPath := fields[7]
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil ||
		err5 != nil || err6 != nil || size < 0 ||
		!isValidBlobDigest(digest) || !isValidManifestPath(relPath) {
		return statCacheEntry{}, false
	}
	return statCacheEntry{
		path:      relPath,
		mode:      os.FileMode(modeVal).Perm(),
		size:      size,
		modNano:   modNano,
		ctimeNano: ctimeNano,
		dev:       dev,
		ino:       ino,
		digest:    digest,
	}, true
}

func makeStatCacheEntry(relativePath string, info fs.FileInfo, digest string) (statCacheEntry, bool) {
	ctimeNano, dev, ino, ok := fileStatIdentity(info)
	if !ok || !isValidBlobDigest(digest) {
		return statCacheEntry{}, false
	}
	return statCacheEntry{
		path:      relativePath,
		mode:      info.Mode().Perm(),
		size:      info.Size(),
		modNano:   info.ModTime().UnixNano(),
		ctimeNano: ctimeNano,
		dev:       dev,
		ino:       ino,
		digest:    digest,
	}, true
}

func (cache *statCache) lookup(store *Store, relativePath string, info fs.FileInfo) (string, bool) {
	if cache == nil || cache.writtenNano <= 0 {
		return "", false
	}
	cached, found := cache.entries[relativePath]
	if !found {
		return "", false
	}
	ctimeNano, dev, ino, ok := fileStatIdentity(info)
	if !ok {
		return "", false
	}
	modNano := info.ModTime().UnixNano()
	if cached.mode != info.Mode().Perm() ||
		cached.size != info.Size() ||
		cached.modNano != modNano ||
		cached.ctimeNano != ctimeNano ||
		cached.dev != dev ||
		cached.ino != ino {
		return "", false
	}
	cutoff := cache.writtenNano - statCacheRacyMargin
	if modNano >= cutoff || ctimeNano >= cutoff {
		return "", false
	}
	if !store.hasBlob(cached.digest) {
		return "", false
	}
	return cached.digest, true
}

func (store *Store) saveStatCache(previous *statCache, entries []statCacheEntry, scanStartNano int64, hadMiss bool) {
	if !hadMiss && previous != nil && len(previous.entries) == len(entries) {
		return
	}
	slices.SortFunc(entries, func(left, right statCacheEntry) int {
		return cmp.Compare(left.path, right.path)
	})
	var builder strings.Builder
	fmt.Fprintf(&builder, "%s\t%d\n", statCacheHeader, scanStartNano)
	for _, entry := range entries {
		fmt.Fprintf(&builder, "%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n",
			uint32(entry.mode), entry.size, entry.modNano, entry.ctimeNano,
			entry.dev, entry.ino, entry.digest, entry.path)
	}
	_ = atomicfile.Write(
		filepath.Join(store.Dir, statCacheFile),
		[]byte(builder.String()), 0o644)
}
