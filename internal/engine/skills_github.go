package engine

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Shared HTTP clients reuse TLS sessions and HTTP/2 connections across parallel skill and release requests.
var (
	sharedHTTPTransport = func() *http.Transport {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = archiveStall
		// No Accept-Encoding: the ETag of the archive is the same in each run.
		tr.DisableCompression = true
		tr.MaxIdleConnsPerHost = 16
		return tr
	}()
	sharedArchiveClient  = &http.Client{Transport: sharedHTTPTransport}
	sharedRedirectClient = &http.Client{
		Timeout:       30 * time.Second,
		Transport:     sharedHTTPTransport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	sharedAssetClient = &http.Client{
		Timeout:   time.Minute,
		Transport: sharedHTTPTransport,
	}
)

// GitHubBase and CodeloadBase are the GitHub hosts for skill downloads.
var (
	GitHubBase   = "https://github.com"
	CodeloadBase = "https://codeload.github.com"
)

// remoteSkills holds the skills that this run read, so that all machines share one read for
// each source.
var remoteSkills = struct {
	sync.Mutex
	done map[string]*remoteSkillResult
}{done: map[string]*remoteSkillResult{}}

type remoteSkillResult struct {
	once  sync.Once
	src   string
	files []skillFile
	err   error
}

// remoteSkillOnce runs load once in a run for each key. A canceled load is not kept, so that a
// later call tries again.
func remoteSkillOnce(ctx context.Context, key string, load func() (src string, files []skillFile, err error)) (string, []skillFile, error) {
	remoteSkills.Lock()
	r, ok := remoteSkills.done[key]
	if !ok {
		r = &remoteSkillResult{}
		remoteSkills.done[key] = r
	}
	remoteSkills.Unlock()
	r.once.Do(func() { r.src, r.files, r.err = load() })
	if r.err != nil && ctx.Err() != nil {
		remoteSkills.Lock()
		if remoteSkills.done[key] == r {
			delete(remoteSkills.done, key)
		}
		remoteSkills.Unlock()
	}
	return r.src, r.files, r.err
}

// loadGitHubSkill downloads a skill folder from a GitHub repository. folder "" is the top of the
// repository. ref "" is the latest release.
func loadGitHubSkill(ctx context.Context, repo, folder, ref, name, origin string) (*SkillSource, error) {
	key := "github\x00" + repo + "\x00" + folder + "\x00" + ref
	src, files, err := remoteSkillOnce(ctx, key, func() (string, []skillFile, error) {
		r := ref
		if r == "" {
			// The latest release is usually the one of the last run: ask whether its archive
			// changed at the same time. downloadSkill below then finds the checked archive.
			last := lastTag(repo)
			pctx, cancel := context.WithCancel(ctx)
			defer cancel()
			if last != "" {
				go func() { _, _ = downloadSkill(pctx, repo, folder, last) }()
			}
			var err error
			if r, err = latestReleaseOnce(ctx, repo); err != nil {
				return "", nil, err
			}
			if r != last {
				cancel()
				rememberTag(repo, r)
			}
		}
		src := "github.com/" + repo
		if folder != "" {
			src += "/" + folder
		}
		src += "@" + r
		files, err := downloadSkill(ctx, repo, folder, r)
		return src, files, err
	})
	if err != nil {
		return nil, fmt.Errorf("skill %s (%s): %w", name, origin, err)
	}
	return &SkillSource{Name: name, Dir: src, Origin: origin, files: files}, nil
}

// lastTagPath is the cache file with the latest release of a repository in the last run.
func lastTagPath(repo string) (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(repo))
	return filepath.Join(dir, "fam", "github", hex.EncodeToString(sum[:16])+".latest"), nil
}

func lastTag(repo string) string {
	p, err := lastTagPath(repo)
	if err != nil {
		return ""
	}
	b, _ := os.ReadFile(p)
	return string(b)
}

// rememberTag saves the latest release. Without the file, the next run only asks one question
// after the other.
func rememberTag(repo, tag string) {
	if p, err := lastTagPath(repo); err == nil {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(tag), 0o644)
	}
}

// latestTags holds the latest release tag of each repository for this run.
var latestTags = struct {
	sync.Mutex
	done map[string]*latestTag
}{done: map[string]*latestTag{}}

type latestTag struct {
	once sync.Once
	tag  string
	err  error
}

// latestReleaseOnce asks GitHub for the latest release of a repository once in a run, so that
// all skills of one repository come from the same release.
func latestReleaseOnce(ctx context.Context, repo string) (string, error) {
	latestTags.Lock()
	t, ok := latestTags.done[repo]
	if !ok {
		t = &latestTag{}
		latestTags.done[repo] = t
	}
	latestTags.Unlock()
	t.once.Do(func() { t.tag, t.err = latestRelease(ctx, repo) })
	if t.err != nil && ctx.Err() != nil {
		latestTags.Lock()
		if latestTags.done[repo] == t {
			delete(latestTags.done, repo)
		}
		latestTags.Unlock()
	}
	return t.tag, t.err
}

// latestRelease returns the tag of the latest release of a repository. It reads the redirect of
// /releases/latest, so it needs no API token.
func latestRelease(ctx context.Context, repo string) (string, error) {
	u := GitHubBase + "/" + repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := doRetry(ctx, sharedRedirectClient, req)
	if err != nil {
		return "", fmt.Errorf("find the latest release of %s: %w", repo, err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	// The tag is everything after /releases/tag/. A tag can contain slashes (skills/v1).
	_, tag, ok := strings.Cut(loc, "/releases/tag/")
	if resp.StatusCode < 300 || resp.StatusCode >= 400 || !ok || tag == "" {
		return "", fmt.Errorf("%s has no release (HTTP %d from %s). Set `ref` for a skill, or `tag` for a release binary", repo, resp.StatusCode, u)
	}
	if t, err := url.PathUnescape(tag); err == nil {
		tag = t
	}
	return tag, nil
}

// Limits of a skill download. The archive is the whole repository, so FAM reads at most
// maxArchive uncompressed bytes, and keeps only the files of the skill folder.
const (
	maxArchive    = 1 << 30
	maxSkillFile  = 16 << 20
	maxSkillBytes = 64 << 20
	maxSkillFiles = 5000
)

// downloadSkill reads the files of one folder from the archive of a repository at a ref. FAM
// keeps the archive in its cache folder, and asks GitHub once in a run whether it changed.
func downloadSkill(ctx context.Context, repo, folder, ref string) ([]skillFile, error) {
	segs := strings.Split(ref, "/")
	for i, sg := range segs {
		segs[i] = url.PathEscape(sg)
	}
	u := CodeloadBase + "/" + repo + "/tar.gz/" + strings.Join(segs, "/")
	return downloadCached(ctx, repo, ref, u, maxArchive, "gh\x00"+folder, func(r io.Reader, _ *io.SectionReader) ([]skillFile, error) {
		return readSkill(tarEntries(r, u), folder, u, true)
	})
}

type extractedSkillCache struct {
	ETag  string               `json:"etag"`
	Files []extractedSkillFile `json:"files"`
}

type extractedSkillFile struct {
	Rel  string `json:"rel"`
	Data []byte `json:"data"`
	Exec bool   `json:"exec,omitempty"`
}

func extractedCachePath(key, ref, hint string) (string, bool) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", false
	}
	sum := sha256.Sum256([]byte(key + "\x00" + ref + "\x00" + hint))
	return filepath.Join(dir, "fam", "github", "extracted", hex.EncodeToString(sum[:16])+".json"), true
}

const maxExtractedCacheBytes = maxSkillBytes*2 + (1 << 20)

func readExtractedCache(cachePath, etag string) ([]skillFile, bool) {
	if etag == "" || cachePath == "" {
		return nil, false
	}
	f, err := os.Open(cachePath)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() || st.Size() > maxExtractedCacheBytes {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxExtractedCacheBytes+1))
	if err != nil || int64(len(b)) > maxExtractedCacheBytes {
		return nil, false
	}
	var ec extractedSkillCache
	if err := json.Unmarshal(b, &ec); err != nil || ec.ETag != etag || len(ec.Files) == 0 || len(ec.Files) > maxSkillFiles {
		return nil, false
	}
	files := make([]skillFile, 0, len(ec.Files))
	seen := make(map[string]bool, len(ec.Files))
	var total int64
	hasSkillMD := false
	for _, f := range ec.Files {
		rel := f.Rel
		if rel == "" || strings.ContainsRune(rel, 0) || path.IsAbs(rel) || path.Clean(rel) != rel || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || rel == managedMarker || strings.HasPrefix(rel, managedMarker+"/") {
			return nil, false
		}
		if seen[rel] {
			return nil, false
		}
		seen[rel] = true
		if int64(len(f.Data)) > maxSkillFile {
			return nil, false
		}
		total += int64(len(f.Data))
		if total > maxSkillBytes {
			return nil, false
		}
		if rel == "SKILL.md" {
			hasSkillMD = true
		}
		files = append(files, skillFile{rel: rel, data: f.Data, exec: f.Exec})
	}
	if !hasSkillMD {
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(cachePath, now, now)
	return files, true
}

func writeExtractedCache(cachePath, etag string, files []skillFile) {
	if etag == "" || cachePath == "" || len(files) == 0 {
		return
	}
	ec := extractedSkillCache{ETag: etag, Files: make([]extractedSkillFile, len(files))}
	for i, f := range files {
		ec.Files[i] = extractedSkillFile{Rel: f.rel, Data: f.data, Exec: f.exec}
	}
	b, err := json.Marshal(ec)
	if err != nil {
		return
	}
	dir := filepath.Dir(cachePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".extract-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return
	}
	if err := os.Rename(tmpName, cachePath); err != nil {
		os.Remove(tmpName)
	}
}

// downloadCached downloads u through the archive cache (key and ref name the cache file) and
// reads it with read. sec is the cached file; it is nil when the cache folder cannot keep the
// download, and read then gets only the stream r. A damaged cache file is downloaded once more.
func downloadCached(ctx context.Context, key, ref, u string, limit int64, extractHint string, read func(r io.Reader, sec *io.SectionReader) ([]skillFile, error)) ([]skillFile, error) {
	var extPath string
	if extractHint != "" {
		extPath, _ = extractedCachePath(key, ref, extractHint)
	}
	for attempt := 0; ; attempt++ {
		a, direct, err := cachedDownloadFor(ctx, key, ref, u, attempt > 0, limit)
		if errors.Is(err, errNoCache) {
			// The cache folder cannot keep the archive: read the download directly.
			if direct == nil {
				if direct, err = fetchArchive(ctx, u, ""); err != nil {
					return nil, err
				}
			}
			defer direct.Close()
			return read(&capReader{r: direct, left: limit}, nil)
		}
		if err != nil {
			return nil, err
		}
		if attempt == 0 && extPath != "" {
			if cached, ok := readExtractedCache(extPath, a.etagValue()); ok {
				return cached, nil
			}
		}
		sec := a.section()
		files, err := read(sec, sec)
		var ae *archiveError
		if err != nil && errors.As(err, &ae) && attempt == 0 {
			// A damaged file in the cache: download it again, without the ETag.
			continue
		}
		if err == nil && extPath != "" {
			writeExtractedCache(extPath, a.etagValue(), files)
		}
		return files, err
	}
}

// archiveError is an error of the archive data (gzip or tar), not of the skill folder in it.
type archiveError struct{ err error }

func (e *archiveError) Error() string { return e.err.Error() }
func (e *archiveError) Unwrap() error { return e.err }

// badArchive marks an error of the archive data. A too large archive is not damaged: a second
// download does not help.
func badArchive(u string, err error) error {
	err = fmt.Errorf("read the archive %s: %w", u, err)
	if errors.Is(err, errArchiveTooLarge) {
		return err
	}
	return &archiveError{err}
}

// errNoCache: the cache folder cannot keep an archive (no cache folder, no write access, or a
// full disk).
var errNoCache = errors.New("the cache folder cannot keep the archive")

// A cached download starts with a line that holds its ETag. The downloaded bytes follow.

// archiveCache holds the archive of each repository and ref that this run checked. The lock of
// an entry makes all skills of one repository and ref wait for one download.
var archiveCache = struct {
	sync.Mutex
	entries map[string]*runArchive
}{entries: map[string]*runArchive{}}

// runArchive is an open cache file that GitHub confirmed in this run. All skills of the run read
// this same file, also when another process replaces or removes its path.
type runArchive struct {
	mu      sync.Mutex
	file    *os.File
	data    int64 // offset of the downloaded bytes
	size    int64
	etag    string
	bad     *os.File // the file that a reader found damaged
	noCache bool     // the cache folder cannot keep this archive in this run
}

func (a *runArchive) reader() io.Reader { return a.section() }

func (a *runArchive) etagValue() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.etag
}

func (a *runArchive) section() *io.SectionReader {
	a.mu.Lock()
	defer a.mu.Unlock()
	return io.NewSectionReader(a.file, a.data, a.size-a.data)
}

// cachedArchiveFor returns the checked archive of this run. With repair, a damaged archive is
// downloaded again (once for each damaged file). With errNoCache, direct is a started download
// that the caller reads (nil when there is none).
func cachedArchiveFor(ctx context.Context, repo, ref, u string, repair bool) (a *runArchive, direct *stallReader, err error) {
	return cachedDownloadFor(ctx, repo, ref, u, repair, maxArchive)
}

// cachedDownloadFor also serves release assets, with a separate key and size limit.
func cachedDownloadFor(ctx context.Context, repo, ref, u string, repair bool, limit int64) (a *runArchive, direct *stallReader, err error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil, nil, errNoCache
	}
	dir = filepath.Join(dir, "fam", "github")
	// The file name is a hash, so that no repository or ref can give a path outside the folder.
	sum := sha256.Sum256([]byte(repo + "\x00" + ref))
	path := filepath.Join(dir, hex.EncodeToString(sum[:16])+".tar.gz")
	archiveCache.Lock()
	a, ok := archiveCache.entries[path]
	if !ok {
		a = &runArchive{}
		archiveCache.entries[path] = a
	}
	archiveCache.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.noCache {
		return nil, nil, errNoCache
	}
	if a.file != nil && repair && a.bad == nil {
		a.bad = a.file
		a.file = nil
	}
	if a.file != nil {
		return a, nil, nil
	}
	pruneOnce.Do(func() { pruneArchives(dir) })
	// Read the ETag from the file that a 304 confirms, also when another process replaces the
	// path meanwhile.
	var old *os.File
	etag := ""
	if !repair {
		if f, err := os.Open(path); err == nil {
			old = f
			etag, _ = readETag(f)
		}
	}
	f, direct, err := refreshArchive(ctx, dir, path, u, old, etag, limit)
	if errors.Is(err, errNoCache) {
		// Every later skill of this archive also reads its own download.
		a.noCache = true
		return nil, direct, err
	}
	if err != nil {
		return nil, nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, nil, err
	}
	confirmedETag, err := readETag(f)
	if err != nil {
		f.Close()
		return nil, nil, badArchive(u, err)
	}
	pos, _ := f.Seek(0, io.SeekCurrent)
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	a.file, a.data, a.size, a.etag = f, pos, st.Size(), confirmedETag
	return a, nil, nil
}

// refreshArchive asks GitHub for the archive with the ETag of the cached file old, and returns
// an open cache file. GitHub answers 304 when the archive did not change (also for a branch, or
// a tag that did not move): then old is the result. Otherwise FAM saves the new archive with an
// atomic rename. refreshArchive closes old when it does not return it. When the cache folder
// cannot take the archive before FAM read any data, it returns errNoCache with the download as
// direct.
func refreshArchive(ctx context.Context, dir, path, u string, old *os.File, etag string, limit int64) (*os.File, *stallReader, error) {
	if old != nil && etag == "" {
		old.Close()
		old = nil
	}
	body, err := fetchArchive(ctx, u, etag)
	if old != nil && (err != nil || body != nil) {
		old.Close()
	}
	if err != nil {
		return nil, nil, err
	}
	if body == nil {
		return old, nil, nil // 304
	}
	f, err := saveArchive(dir, path, u, body, limit)
	if errors.Is(err, errNoCache) && !body.started.Load() {
		return nil, body, err
	}
	body.Close()
	return f, nil, err
}

// saveArchive writes a download into a temporary file in the cache folder, renames it to path,
// and returns it open. An error of the cache folder gives errNoCache.
func saveArchive(dir, path, u string, body *stallReader, limit int64) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, errNoCache
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return nil, errNoCache
	}
	keep := false
	defer func() {
		if !keep {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	w := &trackWriter{w: tmp}
	if _, err := fmt.Fprintf(w, "%s\n", body.etag); err != nil {
		return nil, errNoCache
	}
	if _, err := io.Copy(w, &capReader{r: body, left: limit}); err != nil {
		if w.err != nil {
			return nil, errNoCache
		}
		return nil, fmt.Errorf("download %s: %w", u, err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		// The download is complete: this run reads the open file, and the next run downloads
		// it again.
		os.Remove(tmp.Name())
	}
	keep = true
	return tmp, nil
}

// trackWriter remembers a write error, so that FAM can tell a full disk from a network error.
type trackWriter struct {
	w   io.Writer
	err error
}

func (t *trackWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if err != nil {
		t.err = err
	}
	return n, err
}

// validETag: an ETag that FAM can send back (visible ASCII, at most 512 bytes).
func validETag(s string) bool {
	if s == "" || len(s) > 512 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// readETag reads the first line of a cached archive file. An invalid ETag gives "" with no
// error: FAM then downloads without a condition.
func readETag(f *os.File) (string, error) {
	var b [1]byte
	var line []byte
	for len(line) <= 512 {
		if _, err := io.ReadFull(f, b[:]); err != nil {
			return "", fmt.Errorf("the cached archive %s has no ETag line: %w", f.Name(), err)
		}
		if b[0] == '\n' {
			if !validETag(string(line)) {
				return "", nil
			}
			return string(line), nil
		}
		line = append(line, b[0])
	}
	return "", fmt.Errorf("the cached archive %s has no ETag line", f.Name())
}

// archiveMaxAge: FAM removes a cached archive that no run used for this time.
const archiveMaxAge = 30 * 24 * time.Hour

var pruneOnce sync.Once

// pruneArchives removes old archives and temporary files that a stopped run left. A run that
// still reads a removed file keeps its open file.
func pruneArchives(dir string) {
	pruneDir := func(d string) {
		entries, err := os.ReadDir(d)
		if err != nil {
			return
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			age := time.Since(info.ModTime())
			if age > archiveMaxAge || ((strings.HasPrefix(e.Name(), ".download-") || strings.HasPrefix(e.Name(), ".extract-")) && age > 24*time.Hour) {
				_ = os.Remove(filepath.Join(d, e.Name()))
			}
		}
	}
	pruneDir(dir)
	pruneDir(filepath.Join(dir, "extracted"))
}

// archiveStall: a download fails when no data arrives for this time. A large archive on a slow
// line can take many minutes, so there is no limit for the whole download.
const archiveStall = time.Minute

// fetchArchive starts the download of an archive. With an ETag, it returns a nil body when
// GitHub answers 304 (not modified).
func fetchArchive(ctx context.Context, u, etag string) (*stallReader, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	if validETag(etag) {
		req.Header.Set("If-None-Match", etag)
	} else {
		etag = ""
	}
	resp, err := doRetry(ctx, sharedArchiveClient, req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("download %s: %w", u, err)
	}
	if resp.StatusCode == http.StatusNotModified && etag != "" {
		resp.Body.Close()
		cancel()
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("download %s: HTTP %d", u, resp.StatusCode)
	}
	newTag := resp.Header.Get("ETag")
	if !validETag(newTag) {
		newTag = ""
	}
	sr := &stallReader{body: resp.Body, cancel: cancel, etag: newTag}
	sr.last.Store(time.Now().UnixNano())
	sr.timer = time.AfterFunc(archiveStall, sr.check)
	return sr, nil
}

// stallReader cancels its download when no data arrives for archiveStall.
type stallReader struct {
	body    io.ReadCloser
	timer   *time.Timer
	cancel  context.CancelFunc
	etag    string
	last    atomic.Int64 // time of the last data, in Unix nanoseconds
	stalled atomic.Bool
	closed  atomic.Bool
	started atomic.Bool // a Read returned data
}

// check runs from the timer. It cancels the download only when the last data is older than
// archiveStall; otherwise it waits for the rest of the time.
func (s *stallReader) check() {
	if s.closed.Load() {
		return
	}
	idle := time.Since(time.Unix(0, s.last.Load()))
	if idle < archiveStall {
		s.timer.Reset(archiveStall - idle)
		return
	}
	s.stalled.Store(true)
	s.cancel()
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.body.Read(p)
	if n > 0 {
		s.last.Store(time.Now().UnixNano())
		s.started.Store(true)
	}
	if err != nil && err != io.EOF && s.stalled.Load() {
		err = fmt.Errorf("no data for %s", archiveStall)
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.closed.Store(true)
	s.timer.Stop()
	err := s.body.Close()
	s.cancel()
	return err
}

// archiveEntry is one entry of a .tar.gz or .zip archive.
type archiveEntry struct {
	name    string
	regular bool
	symlink bool
	link    string // the target of a symbolic link
	size    int64
	exec    bool
	open    func() (io.Reader, error)
}

// entryWalker calls fn for each entry of an archive. An error of fn stops the walk and comes
// back unchanged; an error of the archive data is an *archiveError.
type entryWalker func(fn func(e archiveEntry) error) error

// tarEntries walks a .tar.gz stream.
func tarEntries(archive io.Reader, u string) entryWalker {
	return func(fn func(e archiveEntry) error) error {
		gz, err := gzip.NewReader(&capReader{r: archive, left: maxArchive})
		if err != nil {
			return badArchive(u, err)
		}
		data := &capReader{r: gz, left: maxArchive}
		tr := tar.NewReader(data)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				// Read the rest of the gzip stream, so that its checksum finds a damaged archive.
				if _, err := io.Copy(io.Discard, data); err != nil {
					return badArchive(u, err)
				}
				return nil
			}
			if err != nil {
				return badArchive(u, err)
			}
			if h.Typeflag == tar.TypeXGlobalHeader {
				continue
			}
			e := archiveEntry{name: h.Name, size: h.Size, exec: h.Mode&0o100 != 0, open: func() (io.Reader, error) { return tr, nil }}
			switch h.Typeflag {
			case tar.TypeReg:
				e.regular = true
			case tar.TypeSymlink:
				e.symlink, e.link = true, h.Linkname
			}
			if err := fn(e); err != nil {
				return err
			}
		}
	}
}

// zipEntries walks a .zip archive.
func zipEntries(ra io.ReaderAt, size int64, u string) entryWalker {
	return func(fn func(e archiveEntry) error) error {
		zr, err := zip.NewReader(ra, size)
		if err != nil {
			return badArchive(u, err)
		}
		for _, f := range zr.File {
			mode := f.Mode()
			e := archiveEntry{name: f.Name, size: int64(f.UncompressedSize64), exec: mode.Perm()&0o100 != 0, open: func() (io.Reader, error) { return f.Open() }}
			switch {
			case mode&os.ModeSymlink != 0:
				r, err := f.Open()
				if err != nil {
					return badArchive(u, err)
				}
				target, err := io.ReadAll(io.LimitReader(r, 4096))
				r.Close()
				if err != nil {
					return badArchive(u, err)
				}
				e.symlink, e.link = true, string(target)
			case mode.IsRegular():
				e.regular = true
			}
			if err := fn(e); err != nil {
				return err
			}
		}
		return nil
	}
}

// skillFolder collects the files of one skill folder from an archive. err is the first error
// of this folder: FAM reports it only when it selects this folder.
type skillFolder struct {
	files []skillFile
	byRel map[string]int
	links map[string]string // rel path in the folder -> link target, relative to the folder
	total int
	err   error
}

func newSkillFolder() *skillFolder {
	return &skillFolder{byRel: map[string]int{}, links: map[string]string{}}
}

func (c *skillFolder) empty() bool { return len(c.files) == 0 && len(c.links) == 0 }

// readSkill reads the files of one folder ("" for the top) of an archive. With strict, the
// archive has one top folder (a GitHub archive: <name>-<ref>/), and folder is relative to it.
// Otherwise folder is relative to the one top folder when the archive has one and the folder is
// in it, and to the top of the archive in all other cases.
func readSkill(walk entryWalker, folder, u string, strict bool) ([]skillFile, error) {
	where := "the top"
	if folder != "" {
		where = "the folder " + folder
	}
	fail := func(format string, a ...any) error {
		return fmt.Errorf("skill in %s of %s: %s", where, u, fmt.Sprintf(format, a...))
	}
	folder = strings.Trim(folder, "/")
	under := func(p string) (string, bool) {
		if folder == "" {
			return p, p != ""
		}
		rel, ok := strings.CutPrefix(p, folder+"/")
		return rel, ok && rel != ""
	}
	inTop, atRoot := newSkillFolder(), newSkillFolder()
	tops := map[string]bool{}
	// match is one candidate folder that an entry belongs to.
	type match struct {
		c   *skillFolder
		rel string
	}
	err := walk(func(e archiveEntry) error {
		name := path.Clean("/" + e.name)[1:]
		if name == "" {
			return nil
		}
		top, rest, _ := strings.Cut(name, "/")
		tops[top] = true
		if strict && len(tops) > 1 {
			return fail("the archive has more than one top folder")
		}
		var ms []match
		if rel, ok := under(rest); ok {
			ms = append(ms, match{inTop, rel})
		}
		if !strict {
			if rel, ok := under(name); ok {
				ms = append(ms, match{atRoot, rel})
			}
		}
		// Skip a folder with an error, and FAM's own marker file and anything below it.
		kept := ms[:0]
		for _, m := range ms {
			if m.c.err == nil && m.rel != managedMarker && !strings.HasPrefix(m.rel, managedMarker+"/") {
				kept = append(kept, m)
			}
		}
		ms = kept
		if len(ms) == 0 {
			return nil
		}
		switch {
		case e.symlink:
			for _, m := range ms {
				if path.IsAbs(e.link) {
					m.c.links[m.rel] = e.link
				} else {
					m.c.links[m.rel] = path.Clean(path.Join(path.Dir(m.rel), e.link))
				}
			}
		case e.regular:
			// Check the limits of each folder first. A folder over a limit keeps its error.
			read := ms[:0]
			for _, m := range ms {
				switch {
				case e.size > maxSkillFile:
					m.c.err = fail("the file %s has %d bytes, more than the limit of %d", m.rel, e.size, maxSkillFile)
				case m.c.total+int(e.size) > maxSkillBytes || len(m.c.files) >= maxSkillFiles:
					m.c.err = fail("the folder has more than %d bytes or %d files", maxSkillBytes, maxSkillFiles)
				default:
					read = append(read, m)
				}
			}
			if len(read) == 0 {
				return nil
			}
			// Read the entry once: a tar entry is a stream that only one read can consume.
			r, err := e.open()
			if err != nil {
				return badArchive(u, err)
			}
			tooLarge := fail("the file %s has more than %d bytes", read[0].rel, maxSkillFile)
			data, err := io.ReadAll(&capReader{r: r, left: maxSkillFile, limitError: tooLarge})
			if cl, ok := r.(io.Closer); ok {
				cl.Close()
			}
			if errors.Is(err, tooLarge) {
				for _, m := range read {
					m.c.err = tooLarge
				}
				return nil
			}
			if err != nil {
				return badArchive(u, err)
			}
			for _, m := range read {
				m.c.total += len(data)
				m.c.byRel[m.rel] = len(m.c.files)
				m.c.files = append(m.c.files, skillFile{rel: m.rel, data: data, exec: e.exec})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c := inTop
	if !strict && (len(tops) != 1 || (inTop.empty() && inTop.err == nil)) {
		c = atRoot
	}
	if c.err != nil {
		return nil, c.err
	}
	// A link in the folder becomes a copy of the file that it points to (as for local skills).
	// The target must be a file in the same folder.
	// The copies count against the same limits as regular files.
	for rel, target := range c.links {
		// Follow a chain of links (alias.md -> other.md -> file), at most 16 steps.
		for hops := 0; hops < 16; hops++ {
			next, isLink := c.links[target]
			if !isLink {
				break
			}
			target = next
		}
		i, ok := c.byRel[target]
		if !ok || path.IsAbs(target) {
			return nil, fail("the link %s does not point to a file in the skill folder", rel)
		}
		f := c.files[i]
		c.total += len(f.data)
		if c.total > maxSkillBytes || len(c.files) >= maxSkillFiles {
			return nil, fail("the folder has more than %d bytes or %d files", maxSkillBytes, maxSkillFiles)
		}
		c.files = append(c.files, skillFile{rel: rel, data: f.data, exec: f.exec})
	}
	hasSkill := false
	for _, f := range c.files {
		if f.rel == "SKILL.md" {
			hasSkill = true
		}
	}
	if !hasSkill {
		return nil, fail("the folder has no SKILL.md")
	}
	sort.Slice(c.files, func(i, j int) bool { return c.files[i].rel < c.files[j].rel })
	return c.files, nil
}

// errArchiveTooLarge: the archive has more than maxArchive bytes.
var errArchiveTooLarge = fmt.Errorf("the archive is larger than %d bytes", int64(maxArchive))

// capReader limits a stream to `left` bytes. limitError overrides errArchiveTooLarge.
type capReader struct {
	r          io.Reader
	left       int64
	limitError error
}

func (c *capReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if c.left <= 0 {
		// Probe for EOF, so a file at the exact limit is valid.
		var probe [1]byte
		n, err := c.r.Read(probe[:])
		if n > 0 {
			if c.limitError != nil {
				return 0, c.limitError
			}
			return 0, errArchiveTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// doRetry sends a GET request up to three times when the network fails (for example a DNS
// timeout). An HTTP response, also an error status, is not retried.
func doRetry(ctx context.Context, c *http.Client, req *http.Request) (*http.Response, error) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		var resp *http.Response
		resp, err = c.Do(req.Clone(ctx))
		if err == nil {
			return resp, nil
		}
		// Only a network failure (DNS, connect, reset, timeout) is worth another try. Client.Do
		// wraps every error in *url.Error, which is itself a net.Error, so look at the cause.
		cause := err
		var ue *url.Error
		if errors.As(err, &ue) {
			cause = ue.Err
		}
		var ne net.Error
		if ctx.Err() != nil || !errors.As(cause, &ne) {
			return nil, err
		}
	}
	return nil, err
}
