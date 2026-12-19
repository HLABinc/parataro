package parataro

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"math"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	FilesMaxBytes    = 20 * 1024 * 1024
	FilesSweepMaxAge = time.Hour
	filesSandboxRoot = "/root/.hermes"
	filesRemoteHome  = "~/.hermes"
)

// FilesSlack is the part of the Slack client used by attachments.
type FilesSlack interface {
	FileInfo(ctx context.Context, fileID string) (map[string]any, error)
	Download(ctx context.Context, url string, maxBytes int) ([]byte, error)
}

// Files takes the Hermes home and active terminal backend from the caller.
// ResolveDir is the optional equivalent of Hermes get_hermes_dir: without it
// the new layout is used. SandboxBase is for plugin backends that declare a
// cache_path_base. An empty Backend with no SandboxBase is the Python fallback
// (Hermes path helper unavailable); use "local" for the Hermes local backend.
type Files struct {
	Home        string
	Backend     string
	SandboxBase string
	ResolveDir  func(newSubpath, oldName string) string
	Warnf       func(format string, args ...any) // defaults to log.Printf
	Slack       FilesSlack
}

type filesDirectory struct{ name, subpath, legacy string }

var filesSweepDirs = []filesDirectory{
	{"documents", "cache/documents", "document_cache"},
	{"images", "cache/images", "image_cache"},
	{"audio", "cache/audio", "audio_cache"},
	{"videos", "cache/videos", "video_cache"},
	{"spillover", "cache/spillover", ""},
}

var filesAttachments = filesDirectory{"", "attachments/images", "attachments/images"}

// Hermes v0.23.5 maps legacy host directories to these new mount names.
var filesMounts = []filesDirectory{
	filesSweepDirs[0], filesSweepDirs[1], filesSweepDirs[2], filesSweepDirs[3],
	{"", "cache/screenshots", "browser_screenshots"},
	{"", "cache/web", "web_cache"},
	{"", "cache/delegation", "delegation_cache"},
	{"", "cache/spillover", "cache/spillover"},
	{"", "cache/pruned", "cache/pruned"},
	{"", "cache/generated", "cache/generated"},
	{"", "images", "images"},
	{"", "attachments", "attachments"},
	{"", "composer-pastes", "composer-pastes"},
}

func (f Files) filesDir(d filesDirectory) string {
	if f.ResolveDir != nil && d.legacy != "" {
		if dir := f.ResolveDir(d.subpath, d.legacy); dir != "" {
			return dir
		}
	}
	return filepath.Join(f.Home, d.subpath)
}

// AttachmentPaths filters the media_urls the Python shim extracts from the
// event. Event access and turn ownership/cleanup timing stay in that shim;
// only the filtering and filesystem rules live here.
func AttachmentPaths(mediaURLs []any) []string {
	out := []string{}
	for _, item := range mediaURLs {
		if p, ok := item.(string); ok && p != "" && !strings.Contains(p, "://") {
			out = append(out, p)
		}
	}
	return out
}

func filesWithin(root, target string) (string, bool) {
	rel, err := filepath.Rel(root, target)
	return rel, err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Unlike filepath.Abs, don't clean away '..' before resolving symlinks.
func filesAbs(p string) (string, error) {
	if filepath.IsAbs(p) {
		return p, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return wd + string(filepath.Separator) + p, nil
}

// filesResolve is a non-strict realpath for missing leaves, as in pathlib.
func filesResolve(p string) (string, error) {
	abs, err := filesAbs(p)
	if err != nil {
		return "", err
	}
	return filesResolvePath(abs, 0)
}

func filesResolvePath(p string, links int) (string, error) {
	if real, err := filepath.EvalSymlinks(p); err == nil || !errors.Is(err, os.ErrNotExist) {
		return real, err
	}
	parent, name := filepath.Split(strings.TrimRight(p, string(filepath.Separator)))
	if parent == "" {
		return "", os.ErrNotExist
	}
	parent, err := filesResolvePath(parent, links)
	if err != nil {
		return "", err
	}
	p = filepath.Join(parent, name)
	if target, err := os.Readlink(p); err == nil {
		if links >= 40 {
			return "", errors.New("too many symlinks")
		}
		if !filepath.IsAbs(target) {
			target = parent + string(filepath.Separator) + target
		}
		return filesResolvePath(target, links+1)
	}
	return p, nil
}

// Cleanup unlinks selected attachments, never directories or entries outside
// of the cache roots. The Python shim still decides which turn owns each path.
func (f Files) Cleanup(paths []string) int {
	if f.Home == "" || len(paths) == 0 {
		return 0
	}
	warn := f.Warnf
	if warn == nil {
		warn = log.Printf
	}
	roots := map[string]*os.Root{}
	add := func(dir string) {
		real, err := filesResolve(dir)
		if err != nil {
			return
		}
		if _, seen := roots[real]; !seen {
			root, _ := os.OpenRoot(real)
			roots[real] = root
		}
	}
	add(filepath.Join(f.Home, "cache"))
	add(f.filesDir(filesAttachments))
	for _, d := range filesSweepDirs {
		add(f.filesDir(d))
	}
	defer func() {
		for _, root := range roots {
			if root != nil {
				root.Close()
			}
		}
	}()
	n := 0
	for _, p := range paths {
		// pathlib drops redundant slash and '.' components but preserves '..'.
		entry := strings.TrimRight(p, string(filepath.Separator))
		for strings.HasSuffix(entry, "/.") {
			entry = strings.TrimRight(strings.TrimSuffix(entry, "/."), "/")
		}
		parent, leaf := filepath.Split(entry)
		real, err := filesResolve(entry)
		absParent, parentErr := filesAbs(parent)
		var realParent string
		if parentErr == nil {
			realParent, parentErr = filepath.EvalSymlinks(absParent)
		}
		if errors.Is(parentErr, os.ErrNotExist) {
			continue // don't reinterpret 'missing/../file' as an existing entry
		}
		allowed := false
		if leaf != "" && leaf != "." && leaf != ".." && err == nil && parentErr == nil {
			targetAllowed := false
			for dir := range roots {
				if _, ok := filesWithin(dir, real); ok {
					targetAllowed = true
					break
				}
			}
			for dir, root := range roots {
				rel, parentInside := filesWithin(dir, realParent)
				if !targetAllowed || !parentInside {
					continue
				}
				allowed = true
				if root != nil {
					if err := filesUnlink(root, filepath.Join(rel, leaf)); err == nil {
						n++
					} else if !errors.Is(err, os.ErrNotExist) {
						warn("parataro files: delete failed %s: %s", p, err)
					}
				}
				break
			}
		}
		if !allowed {
			warn("parataro files: refused to delete outside cache: %s", p)
		}
	}
	return n
}

func filesUnlink(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return syscall.EISDIR
	}
	return root.Remove(name)
}

// FilesSweepResult includes the Hermes setting that controls spillover
// retention; there is no separate dedicated key.
type FilesSweepResult struct {
	Deleted            map[string]int `json:"deleted"`
	SpilloverRetention FilesRetention `json:"spillover_retention"`
}

type FilesRetention struct {
	ConfigKey    string  `json:"config_key"`
	DedicatedKey *string `json:"dedicated_key"`
}

// Sweep removes only top-level regular files strictly older than maxAge. A
// zero age means no grace period; pass FilesSweepMaxAge for the plugin default.
// Spillovers deleted here are no longer readable via transcript references.
func (f Files) Sweep(now time.Time, maxAge time.Duration) (FilesSweepResult, error) {
	result := FilesSweepResult{map[string]int{}, FilesRetention{ConfigKey: "sessions.retention_days"}}
	if f.Home == "" {
		return result, errors.New("Hermes home is required")
	}
	cutoff := now.Add(-maxAge)
	for _, d := range filesSweepDirs {
		n, err := filesSweepDir(f.filesDir(d), cutoff)
		if err != nil {
			return result, err
		}
		result.Deleted[d.name] = n
	}
	return result, nil
}

func filesSweepDir(dir string, cutoff time.Time) (int, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		info, err := root.Lstat(e.Name())
		if err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) && filesUnlink(root, e.Name()) == nil {
			n++
		}
	}
	return n, nil
}

// FileAllowedChannels is the shim's policy: the current Space (including a
// verified Space in split view), or the requester's own DM for a plain DM.
// ownDM must come from conversations.open for the requester, never tool args.
func FileAllowedChannels(run RunContext, ownDM string) []string {
	out := []string{}
	for _, c := range []*string{run.Space, run.SpaceCanvasOf} {
		if truthyStr(c) && (len(out) == 0 || out[0] != *c) {
			out = append(out, *c)
		}
	}
	if run.Kind == DM && truthyStr(run.Requester) && ownDM != "" {
		out = append(out, ownDM)
	}
	return out
}

func filesShared(info map[string]any, allowed []string) bool {
	for _, group := range []string{"channels", "groups", "ims"} {
		for _, ch := range slackList[string](info, group) {
			for _, id := range allowed {
				if id != "" && ch == id {
					return true
				}
			}
		}
	}
	shares, _ := info["shares"].(map[string]any)
	for _, raw := range shares {
		bucket, _ := raw.(map[string]any)
		for _, id := range allowed {
			if _, ok := bucket[id]; id != "" && ok {
				return true
			}
		}
	}
	return false
}

// Fetch returns the files.fetch result shape. SlackError codes remain in the
// result; transport, malformed metadata, and write failures are Go errors.
func (f Files) Fetch(ctx context.Context, fileID string, allowedChannels []string) (map[string]any, error) {
	if f.Home == "" || f.Slack == nil {
		return nil, errors.New("Hermes home and Slack client are required")
	}
	info, err := f.Slack.FileInfo(ctx, fileID)
	if err != nil {
		return filesFetchError(err)
	}
	if !filesShared(info, allowedChannels) {
		return map[string]any{"ok": false, "error": "not_shared_in_allowed_channels"}, nil
	}
	size, err := filesDeclaredSize(info["size"])
	if err != nil {
		return nil, err
	}
	if size > FilesMaxBytes {
		return map[string]any{"ok": false, "error": "too_large", "size": size}, nil
	}
	url, _ := info["url_private_download"].(string)
	if url == "" {
		url, _ = info["url_private"].(string)
	}
	if url == "" {
		return map[string]any{"ok": false, "error": "no_download_url"}, nil
	}
	data, err := f.Slack.Download(ctx, url, FilesMaxBytes)
	if err != nil {
		return filesFetchError(err)
	}
	if len(data) > FilesMaxBytes {
		return map[string]any{"ok": false, "error": "too_large"}, nil
	}
	name, _ := info["name"].(string)
	if name == "" {
		name = "file"
	}
	mimetype, _ := info["mimetype"].(string)
	p, err := f.filesSave(name, mimetype, data)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "path": p, "sandbox_path": f.AgentPath(p),
		"name": name, "mimetype": mimetype, "size": len(data)}, nil
}

func filesFetchError(err error) (map[string]any, error) {
	var se *SlackError
	if errors.As(err, &se) {
		return map[string]any{"ok": false, "error": se.Code}, nil
	}
	return nil, err
}

func filesDeclaredSize(v any) (int64, error) {
	switch s := v.(type) {
	case nil:
		return 0, nil
	case float64:
		if s >= math.MinInt64 && s < -float64(math.MinInt64) {
			return int64(s), nil
		}
	case int:
		return int64(s), nil
	case int64:
		return s, nil
	case string:
		if s == "" {
			return 0, nil
		}
		if size, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return size, nil
		}
	case json.Number:
		return filesDeclaredSize(string(s))
	case bool:
		if s {
			return 1, nil
		}
		return 0, nil
	}
	return 0, errors.New("invalid Slack file size")
}

func (f Files) filesSave(name, mimetype string, data []byte) (string, error) {
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(nonce[:])
	dir := f.filesDir(filesSweepDirs[0])
	filename := "doc_" + id + "_" + filesSafeName(name)
	if strings.HasPrefix(mimetype, "image/") {
		dir = f.filesDir(filesSweepDirs[1])
		filename = "img_" + id + filesImageExt(name, mimetype)
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	out, err := root.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "", err
	}
	_, writeErr := out.Write(data)
	if err := errors.Join(writeErr, out.Close()); err != nil {
		_ = root.Remove(filename)
		return "", err
	}
	return filepath.Join(dir, filename), nil
}

func filesBasename(name string) string {
	base := ""
	for _, s := range strings.Split(name, "/") {
		if s != "." && s != "" {
			base = s
		}
	}
	return base
}

var filesStripName = regexp.MustCompile(`^[` + pythonSpace + `]+|[` + pythonSpace + `]+$`)
var filesExt = regexp.MustCompile(`(?i)^\.[a-z0-9]{1,8}$`)

func filesSafeName(name string) string {
	s := strings.Map(func(r rune) rune {
		if r <= 0x1f {
			return -1
		}
		return r
	}, filesBasename(name))
	s = filesStripName.ReplaceAllString(s, "")
	switch s {
	case "", ".", "..", "/":
		return "document"
	default:
		return s
	}
}

func filesImageExt(name, mimetype string) string {
	base := filesBasename(name)
	if ext := path.Ext(base); len(ext) < len(strings.TrimLeft(base, ".")) && filesExt.MatchString(ext) {
		return strings.ToLower(ext)
	}
	// Python's first extension for the common multi-extension MIME types.
	switch mimetype {
	case "image/jpeg":
		return ".jpg"
	case "image/tiff":
		return ".tiff"
	case "image/x-icon", "image/vnd.microsoft.icon":
		return ".ico"
	}
	// shortcut: use the OS MIME database for remaining image types; uncommon MIME aliases may need explicit Python mappings when wired.
	if extensions, _ := mime.ExtensionsByType(mimetype); len(extensions) > 0 {
		return extensions[0]
	}
	return ".jpg"
}

// AgentPath translates a host cache file to the selected backend's path.
// Unlike the Hermes helper it doesn't create missing mount directories.
func (f Files) AgentPath(hostPath string) string {
	if f.Home == "" {
		return hostPath
	}
	base := f.SandboxBase
	switch strings.ToLower(strings.TrimSpace(f.Backend)) {
	case "":
		if base == "" {
			home, homeErr := filesResolve(f.Home)
			real, err := filesResolve(hostPath)
			if rel, ok := filesWithin(home, real); err == nil && homeErr == nil && ok {
				return filesSandboxRoot + "/" + filepath.ToSlash(rel)
			}
			return hostPath
		}
	case "docker", "modal":
		base = filesSandboxRoot
	case "ssh", "daytona", "vercel_sandbox":
		base = filesRemoteHome
	}
	if base == "" {
		return hostPath
	}
	// Hermes checks the configured spelling before trying real paths (the
	// same host directory can be mounted at more than one sandbox path).
	for _, resolve := range []bool{false, true} {
		candidate := hostPath
		if resolve {
			var err error
			candidate, err = filesResolve(hostPath)
			if err != nil {
				break
			}
		} else if strings.Contains("/"+filepath.ToSlash(hostPath)+"/", "/../") {
			continue
		}
		for _, d := range filesMounts {
			dir := f.filesDir(d)
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				continue
			}
			if resolve {
				var err error
				dir, err = filesResolve(dir)
				if err != nil {
					continue
				}
			}
			if rel, ok := filesWithin(dir, candidate); ok {
				return path.Join(base, d.subpath, filepath.ToSlash(rel))
			}
		}
	}
	return hostPath
}
