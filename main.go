// Package main implements a multithreaded static HTTP/1.1 web server using only
// the Go standard library.
//
// Usage:
//
//	go run . [port] [document_root]
//
// Settings are read from webserver.ini next to the executable (or the path in
// WEBSERVER_CONFIG). Priority, highest first: command-line arguments, LOG_LEVEL
// environment variable, webserver.ini, and built-in defaults.
package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// DefaultConfigFilename is the default configuration file name.
	DefaultConfigFilename = "webserver.ini"
	// AcceptPollInterval bounds how long Accept waits before checking shutdown signals.
	AcceptPollInterval = 1 * time.Second
	// MaxReadChunkSize is the maximum number of bytes read per socket read iteration.
	MaxReadChunkSize = 4096
)

var (
	// ErrHeadersTooLarge indicates the request head exceeded max_header_bytes.
	ErrHeadersTooLarge = errors.New("headers too large")
	// ErrInvalidRequestLine indicates the HTTP request line is malformed.
	ErrInvalidRequestLine = errors.New("invalid request line")
	// ErrNullByteInPath indicates a null byte was present in the decoded request path.
	ErrNullByteInPath = errors.New("null byte in path")
)

// StatusPhrases maps HTTP status codes to their standard reason phrases.
var StatusPhrases = map[int]string{
	200: "OK",
	301: "Moved Permanently",
	400: "Bad Request",
	403: "Forbidden",
	404: "Not Found",
	405: "Method Not Allowed",
	408: "Request Timeout",
	500: "Internal Server Error",
	501: "Not Implemented",
}

const listingTemplate = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>Index of %s</title>
<style>
body { font-family: system-ui, sans-serif; margin: 2rem; color-scheme: light dark; }
table { border-collapse: collapse; }
th, td { text-align: left; padding: 0.2rem 1.5rem 0.2rem 0; }
td.size, th.size { text-align: right; }
</style>
</head>
<body>
<h1>Index of %s</h1>
<table>
<tr><th>Name</th><th>Last modified</th><th class="size">Size</th></tr>
%s
</table>
</body>
</html>
`

// Config holds immutable server and logging settings.
type Config struct {
	Host             string
	Port             int
	Root             string
	DirectoryListing bool
	MaxWorkers       int
	SocketTimeout    time.Duration
	MaxHeaderBytes   int
	FileBufferSize   int
	LogLevel         string
	LogDir           string
	LogMaxBytes      int64
	LogBackups       int
}

// Reply describes the HTTP response to send back to the client.
type Reply struct {
	Status   int
	Head     []byte
	BodyFile *os.File
	BodySize int64
}

// Loggers manages separate server and access loggers with rotating file outputs.
type Loggers struct {
	mu            sync.Mutex
	consoleWriter io.Writer
	consoleLvl    int
	logDir        string
	maxBytes      int64
	backups       int
	serverFile    *os.File
	accessFile    *os.File
	serverBytes   int64
	accessBytes   int64
}

const (
	levelDebug = iota
	levelInfo
	levelWarn
	levelError
)

func parseLogLevel(raw string) (string, int, error) {
	norm := strings.ToUpper(strings.TrimSpace(raw))
	if norm == "WARNING" {
		norm = "WARN"
	}
	switch norm {
	case "DEBUG":
		return "DEBUG", levelDebug, nil
	case "INFO":
		return "INFO", levelInfo, nil
	case "WARN":
		return "WARN", levelWarn, nil
	case "ERROR":
		return "ERROR", levelError, nil
	default:
		return "", 0, fmt.Errorf("invalid log level %q", raw)
	}
}

func defaultConfig() Config {
	return Config{
		Host:             "0.0.0.0",
		Port:             9090,
		Root:             "www",
		DirectoryListing: true,
		MaxWorkers:       32,
		SocketTimeout:    10 * time.Second,
		MaxHeaderBytes:   16384,
		FileBufferSize:   65536,
		LogLevel:         "INFO",
		LogDir:           "logs",
		LogMaxBytes:      5 * 1024 * 1024,
		LogBackups:       5,
	}
}

func resolvePathFromBase(base, raw string) string {
	expanded := raw
	if strings.HasPrefix(raw, "~/") || raw == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if raw == "~" {
				expanded = home
			} else {
				expanded = filepath.Join(home, raw[2:])
			}
		}
	}
	p := filepath.Clean(expanded)
	if filepath.IsAbs(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		return p
	}
	joined := filepath.Join(base, p)
	if resolved, err := filepath.EvalSymlinks(joined); err == nil {
		return resolved
	}
	abs, err := filepath.Abs(joined)
	if err != nil {
		return joined
	}
	return abs
}

func checkPort(port int) (int, error) {
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("port must be between 1 and 65535 (got %d)", port)
	}
	return port, nil
}

func parseBoolSetting(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "y", "on":
		return true, nil
	case "0", "false", "no", "n", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean value %q", raw)
	}
}

func stripInlineComment(line string) string {
	for i := 0; i < len(line); i++ {
		if line[i] == '#' || line[i] == ';' {
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

// ParseINI parses a minimal INI file with [section] headers and key = value pairs.
func ParseINI(content string) (map[string]map[string]string, error) {
	sections := map[string]map[string]string{}
	currentSection := ""

	scanner := bufio.NewScanner(strings.NewReader(content))
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		raw := strings.TrimSpace(stripInlineComment(scanner.Text()))
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
			currentSection = strings.TrimSpace(raw[1 : len(raw)-1])
			if currentSection == "" {
				return nil, fmt.Errorf("line %d: empty section name", lineNum)
			}
			if _, exists := sections[currentSection]; !exists {
				sections[currentSection] = map[string]string{}
			}
			continue
		}
		if currentSection == "" {
			return nil, fmt.Errorf("line %d: key-value pair before any section header", lineNum)
		}
		eqIdx := strings.IndexByte(raw, '=')
		if eqIdx < 0 {
			return nil, fmt.Errorf("line %d: expected key = value", lineNum)
		}
		key := strings.ToLower(strings.TrimSpace(raw[:eqIdx]))
		val := strings.TrimSpace(raw[eqIdx+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		sections[currentSection][key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return sections, nil
}

// LoadConfig builds the server Config from defaults, INI file, environment, and CLI args.
func LoadConfig(args []string, getenv func(string) string, defaultCfgDir string) (Config, string, bool, error) {
	cfg := defaultConfig()

	cfgPathRaw := strings.TrimSpace(getenv("WEBSERVER_CONFIG"))
	var cfgPath string
	if cfgPathRaw != "" {
		cfgPath = resolvePathFromBase(defaultCfgDir, cfgPathRaw)
	} else {
		cfgPath = filepath.Join(defaultCfgDir, DefaultConfigFilename)
	}
	baseDir := filepath.Dir(cfgPath)

	found := false
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Config{}, cfgPath, false, err
		}
		cfg.Root = resolvePathFromBase(baseDir, cfg.Root)
		cfg.LogDir = resolvePathFromBase(baseDir, cfg.LogDir)
	} else {
		found = true
		sections, err := ParseINI(string(data))
		if err != nil {
			return Config{}, cfgPath, found, err
		}

		if srv, ok := sections["server"]; ok {
			if v, ok := srv["host"]; ok && v != "" {
				cfg.Host = v
			}
			if v, ok := srv["port"]; ok {
				p, err := strconv.Atoi(v)
				if err != nil {
					return Config{}, cfgPath, found, fmt.Errorf("invalid port %q: %w", v, err)
				}
				if _, err := checkPort(p); err != nil {
					return Config{}, cfgPath, found, err
				}
				cfg.Port = p
			}
			if v, ok := srv["document_root"]; ok && v != "" {
				cfg.Root = v
			}
			if v, ok := srv["directory_listing"]; ok {
				b, err := parseBoolSetting(v)
				if err != nil {
					return Config{}, cfgPath, found, err
				}
				cfg.DirectoryListing = b
			}
			if v, ok := srv["max_workers"]; ok {
				mw, err := strconv.Atoi(v)
				if err != nil || mw < 1 {
					return Config{}, cfgPath, found, fmt.Errorf("max_workers must be at least 1 (got %q)", v)
				}
				cfg.MaxWorkers = mw
			}
			if v, ok := srv["socket_timeout"]; ok {
				sec, err := strconv.ParseFloat(v, 64)
				if err != nil || sec <= 0 {
					return Config{}, cfgPath, found, fmt.Errorf("socket_timeout must be greater than 0 (got %q)", v)
				}
				cfg.SocketTimeout = time.Duration(sec * float64(time.Second))
			}
			if v, ok := srv["max_header_bytes"]; ok {
				mhb, err := strconv.Atoi(v)
				if err != nil || mhb < 1 {
					return Config{}, cfgPath, found, fmt.Errorf("max_header_bytes must be at least 1 (got %q)", v)
				}
				cfg.MaxHeaderBytes = mhb
			}
			if v, ok := srv["file_buffer_size"]; ok {
				fbs, err := strconv.Atoi(v)
				if err != nil || fbs < 1 {
					return Config{}, cfgPath, found, fmt.Errorf("file_buffer_size must be at least 1 (got %q)", v)
				}
				cfg.FileBufferSize = fbs
			}
		}

		if logSec, ok := sections["logging"]; ok {
			if v, ok := logSec["level"]; ok && v != "" {
				norm, _, err := parseLogLevel(v)
				if err != nil {
					return Config{}, cfgPath, found, err
				}
				cfg.LogLevel = norm
			}
			if v, ok := logSec["directory"]; ok && v != "" {
				cfg.LogDir = v
			}
			if v, ok := logSec["max_bytes"]; ok {
				mb, err := strconv.ParseInt(v, 10, 64)
				if err != nil || mb < 0 {
					return Config{}, cfgPath, found, fmt.Errorf("max_bytes cannot be negative (got %q)", v)
				}
				cfg.LogMaxBytes = mb
			}
			if v, ok := logSec["backup_count"]; ok {
				bc, err := strconv.Atoi(v)
				if err != nil || bc < 0 {
					return Config{}, cfgPath, found, fmt.Errorf("backup_count cannot be negative (got %q)", v)
				}
				cfg.LogBackups = bc
			}
		}

		cfg.Root = resolvePathFromBase(baseDir, cfg.Root)
		cfg.LogDir = resolvePathFromBase(baseDir, cfg.LogDir)
	}

	if envLevel := strings.TrimSpace(getenv("LOG_LEVEL")); envLevel != "" {
		norm, _, err := parseLogLevel(envLevel)
		if err != nil {
			return Config{}, cfgPath, found, err
		}
		cfg.LogLevel = norm
	}

	if len(args) > 1 {
		p, err := strconv.Atoi(args[1])
		if err != nil {
			return Config{}, cfgPath, found, fmt.Errorf("invalid port argument %q: %w", args[1], err)
		}
		if _, err := checkPort(p); err != nil {
			return Config{}, cfgPath, found, fmt.Errorf("invalid port argument %q: %w", args[1], err)
		}
		cfg.Port = p
	}
	if len(args) > 2 {
		cfg.Root = resolvePathFromBase(".", args[2])
	}

	return cfg, cfgPath, found, nil
}

// NewLoggers creates server and access loggers writing to stdout and rotating files.
func NewLoggers(cfg Config, consoleOut io.Writer) (*Loggers, error) {
	if err := os.MkdirAll(cfg.LogDir, 0o755); err != nil {
		return nil, err
	}
	_, lvl, err := parseLogLevel(cfg.LogLevel)
	if err != nil {
		return nil, err
	}

	serverPath := filepath.Join(cfg.LogDir, "webserver.log")
	accessPath := filepath.Join(cfg.LogDir, "access.log")

	sf, err := os.OpenFile(serverPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	af, err := os.OpenFile(accessPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		_ = sf.Close()
		return nil, err
	}

	sInfo, _ := sf.Stat()
	aInfo, _ := af.Stat()

	l := &Loggers{
		consoleWriter: consoleOut,
		consoleLvl:    lvl,
		logDir:        cfg.LogDir,
		maxBytes:      cfg.LogMaxBytes,
		backups:       cfg.LogBackups,
		serverFile:    sf,
		accessFile:    af,
		serverBytes:   sInfo.Size(),
		accessBytes:   aInfo.Size(),
	}
	l.consoleWriter = consoleOut
	return l, nil
}

func (l *Loggers) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	var serverErr error
	if l.serverFile != nil {
		serverErr = l.serverFile.Close()
		l.serverFile = nil
	}

	var accessErr error
	if l.accessFile != nil {
		accessErr = l.accessFile.Close()
		l.accessFile = nil
	}

	if serverErr != nil {
		return serverErr
	}
	return accessErr
}

// consoleWriter is stored on Loggers so console output can be directed cleanly.
var _ = log.LstdFlags

func (l *Loggers) rotateLocked(basePath string, currentFile **os.File, currentBytes *int64) error {
	if l.maxBytes <= 0 {
		return nil
	}
	if *currentFile != nil {
		_ = (*currentFile).Close()
		*currentFile = nil
	}
	if l.backups > 0 {
		for i := l.backups; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", basePath, i)
			if i == l.backups {
				_ = os.Remove(src)
			} else if _, err := os.Stat(src); err == nil {
				_ = os.Rename(src, fmt.Sprintf("%s.%d", basePath, i+1))
			}
		}
		if _, err := os.Stat(basePath); err == nil {
			_ = os.Rename(basePath, basePath+".1")
		}
	} else {
		_ = os.Remove(basePath)
	}
	f, err := os.OpenFile(basePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	*currentFile = f
	*currentBytes = 0
	return nil
}

func (l *Loggers) writeServer(level int, label, msg string) {
	ts := time.Now().UTC().Format("2006-01-02 15:04:05.000")
	line := fmt.Sprintf("%s | %-5s | %s\n", ts, label, msg)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.serverFile != nil {
		if l.maxBytes > 0 && l.serverBytes+int64(len(line)) > l.maxBytes {
			_ = l.rotateLocked(filepath.Join(l.logDir, "webserver.log"), &l.serverFile, &l.serverBytes)
		}
		if l.serverFile != nil {
			n, _ := l.serverFile.WriteString(line)
			l.serverBytes += int64(n)
		}
	}
	if level >= l.consoleLvl && l.consoleWriter != nil {
		_, _ = io.WriteString(l.consoleWriter, line)
	}
}

func (l *Loggers) Debug(msg string, args ...any) {
	l.writeServer(levelDebug, "DEBUG", fmt.Sprintf(msg, args...))
}

func (l *Loggers) Info(msg string, args ...any) {
	l.writeServer(levelInfo, "INFO", fmt.Sprintf(msg, args...))
}

func (l *Loggers) Warn(msg string, args ...any) {
	l.writeServer(levelWarn, "WARN", fmt.Sprintf(msg, args...))
}

func (l *Loggers) Error(msg string, args ...any) {
	l.writeServer(levelError, "ERROR", fmt.Sprintf(msg, args...))
}

// Access logs one access line to access.log and stdout.
func (l *Loggers) Access(client, requestLine string, status int, sent int64, elapsed time.Duration) {
	ts := time.Now().UTC().Format("2006-01-02 15:04:05.000")
	line := fmt.Sprintf("%s | %s \"%s\" %d %dB %.1fms\n",
		ts, client, requestLine, status, sent, float64(elapsed.Microseconds())/1000.0)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.accessFile != nil {
		if l.maxBytes > 0 && l.accessBytes+int64(len(line)) > l.maxBytes {
			_ = l.rotateLocked(filepath.Join(l.logDir, "access.log"), &l.accessFile, &l.accessBytes)
		}
		if l.accessFile != nil {
			n, _ := l.accessFile.WriteString(line)
			l.accessBytes += int64(n)
		}
	}
	if l.consoleWriter != nil {
		_, _ = io.WriteString(l.consoleWriter, line)
	}
}

// BuildResponse constructs a raw HTTP/1.1 response with standard headers.
func BuildResponse(status int, body []byte, contentType string, headOnly bool, extraHeaders map[string]string, contentLength *int64) []byte {
	if contentType == "" {
		contentType = "text/plain; charset=utf-8"
	}
	length := int64(len(body))
	if contentLength != nil {
		length = *contentLength
	}
	reason := StatusPhrases[status]
	lines := []string{
		fmt.Sprintf("HTTP/1.1 %d %s", status, reason),
		fmt.Sprintf("Date: %s", time.Now().UTC().Format(time.RFC1123)),
		"Server: GoWebServer",
		fmt.Sprintf("Content-Type: %s", contentType),
		fmt.Sprintf("Content-Length: %d", length),
	}
	if len(extraHeaders) > 0 {
		keys := make([]string, 0, len(extraHeaders))
		for k := range extraHeaders {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			lines = append(lines, fmt.Sprintf("%s: %s", k, extraHeaders[k]))
		}
	}
	lines = append(lines, "Connection: close", "", "")
	head := []byte(strings.Join(lines, "\r\n"))
	if headOnly {
		return head
	}
	out := make([]byte, 0, len(head)+len(body))
	out = append(out, head...)
	out = append(out, body...)
	return out
}

// ErrorResponse builds a plain-text HTTP error response.
func ErrorResponse(status int, headOnly bool) []byte {
	msg := []byte(fmt.Sprintf("%d %s\n", status, StatusPhrases[status]))
	return BuildResponse(status, msg, "text/plain; charset=utf-8", headOnly, nil, nil)
}

// RedirectResponse builds a 301 Moved Permanently response for location.
func RedirectResponse(location string, headOnly bool) []byte {
	body := []byte("301 Moved Permanently\n")
	return BuildResponse(301, body, "text/plain; charset=utf-8", headOnly, map[string]string{"Location": location}, nil)
}

// ReadRequestHead reads raw request bytes until \r\n\r\n or EOF, enforcing maxHeaderBytes.
func ReadRequestHead(conn net.Conn, maxHeaderBytes int) ([]byte, error) {
	var buf bytes.Buffer
	chunk := make([]byte, MaxReadChunkSize)
	for !bytes.Contains(buf.Bytes(), []byte("\r\n\r\n")) {
		n, err := conn.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if buf.Len() > maxHeaderBytes {
				return nil, ErrHeadersTooLarge
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}
	return buf.Bytes(), nil
}

// ParseRequest parses method, target, HTTP version, and lowercase headers from raw head bytes.
func ParseRequest(raw []byte) (method, target, version string, headers map[string]string, err error) {
	headBytes, _, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	headStr := string(headBytes)
	lines := strings.Split(headStr, "\r\n")
	if len(lines) == 0 {
		return "", "", "", nil, ErrInvalidRequestLine
	}
	parts := strings.Fields(lines[0])
	if len(parts) != 3 {
		return "", "", "", nil, ErrInvalidRequestLine
	}
	method, target, version = parts[0], parts[1], parts[2]
	headers = map[string]string{}
	for _, line := range lines[1:] {
		if k, v, ok := strings.Cut(line, ":"); ok {
			headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return method, target, version, headers, nil
}

// SplitTarget splits target into raw path and query string, dropping any fragment.
func SplitTarget(target string) (rawPath, query string) {
	withoutFrag, _, _ := strings.Cut(target, "#")
	rawPath, query, _ = strings.Cut(withoutFrag, "?")
	return rawPath, query
}

// IsInsideRoot reports whether candidate is root or strictly beneath root.
func IsInsideRoot(root, candidate string) bool {
	cleanRoot := filepath.Clean(root)
	cleanCand := filepath.Clean(candidate)
	if cleanRoot == cleanCand {
		return true
	}
	rel, err := filepath.Rel(cleanRoot, cleanCand)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveCandidatePath(candidate string) string {
	if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
		return resolved
	}
	dir := filepath.Dir(candidate)
	base := filepath.Base(candidate)
	if resolvedDir, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(resolvedDir, base)
	}
	return filepath.Clean(candidate)
}

// ResolvePath maps a request target to a resolved file path inside root, or "" on traversal.
func ResolvePath(root, target string) (string, error) {
	rawPath, _ := SplitTarget(target)
	decoded, err := url.PathUnescape(rawPath)
	if err != nil {
		decoded = rawPath
	}
	if strings.IndexByte(decoded, 0) >= 0 {
		return "", ErrNullByteInPath
	}
	rel := strings.TrimLeft(decoded, "/")
	candidate := resolveCandidatePath(filepath.Join(root, filepath.FromSlash(rel)))
	if !IsInsideRoot(root, candidate) {
		return "", nil
	}
	return candidate, nil
}

func isHiddenEntry(entryPath string) bool {
	base := filepath.Base(entryPath)
	return strings.HasPrefix(base, ".")
}

// IsHidden reports whether targetPath or any component below root is hidden.
func IsHidden(root, targetPath string) bool {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(targetPath)
	if cleanTarget == cleanRoot {
		return false
	}
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return true
	}
	cur := cleanRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if isHiddenEntry(cur) {
			return true
		}
	}
	return false
}

// FormatSize formats byte counts into human-readable base-1024 units.
func FormatSize(numBytes int64) string {
	size := float64(numBytes)
	units := []string{"B", "KB", "MB"}
	for _, unit := range units {
		if size < 1024 {
			if unit == "B" {
				return fmt.Sprintf("%d B", int64(size))
			}
			return fmt.Sprintf("%.1f %s", size, unit)
		}
		size /= 1024
	}
	return fmt.Sprintf("%.1f GB", size)
}

type dirEntryInfo struct {
	isDir    bool
	name     string
	casefold string
	modTime  time.Time
	size     int64
}

// RenderDirectoryListing generates a UTF-8 HTML listing for dir.
func RenderDirectoryListing(root, dir, urlPath string) ([]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	items := make([]dirEntryInfo, 0, len(entries))
	for _, entry := range entries {
		full := filepath.Join(dir, entry.Name())
		if isHiddenEntry(full) {
			continue
		}
		resolved := resolveCandidatePath(full)
		if !IsInsideRoot(root, resolved) {
			continue
		}
		info, err := os.Stat(resolved)
		if err != nil {
			continue
		}
		isDir := info.IsDir()
		items = append(items, dirEntryInfo{
			isDir:    isDir,
			name:     entry.Name(),
			casefold: strings.ToLower(entry.Name()),
			modTime:  info.ModTime(),
			size:     info.Size(),
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].isDir != items[j].isDir {
			return items[i].isDir
		}
		return items[i].casefold < items[j].casefold
	})

	var rows strings.Builder
	if filepath.Clean(dir) != filepath.Clean(root) {
		rows.WriteString(`<tr><td><a href="../">../</a></td><td></td><td class="size"></td></tr>` + "\n")
	}
	for _, item := range items {
		suffix := ""
		if item.isDir {
			suffix = "/"
		}
		encodedName := url.PathEscape(item.name) + suffix
		href := html.EscapeString(encodedName)
		label := html.EscapeString(item.name + suffix)
		modStr := item.modTime.Format("2006-01-02 15:04")
		sizeStr := "-"
		if !item.isDir {
			sizeStr = FormatSize(item.size)
		}
		fmt.Fprintf(&rows, `<tr><td><a href="%s">%s</a></td><td>%s</td><td class="size">%s</td></tr>`+"\n",
			href, label, modStr, sizeStr)
	}

	titleDecoded, err := url.PathUnescape(urlPath)
	if err != nil {
		titleDecoded = urlPath
	}
	escapedTitle := html.EscapeString(titleDecoded)
	page := fmt.Sprintf(listingTemplate, escapedTitle, escapedTitle, rows.String())
	return []byte(page), nil
}

func detectContentType(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	if ext != "" {
		if ctype := mime.TypeByExtension(ext); ctype != "" {
			return ctype
		}
	}
	return "application/octet-stream"
}

func serveFile(filePath string, headOnly bool, loggers *Loggers) (Reply, error) {
	ctype := detectContentType(filePath)
	if headOnly {
		info, err := os.Stat(filePath)
		if err != nil {
			return Reply{}, err
		}
		size := info.Size()
		if loggers != nil {
			loggers.Debug("Headers only for %s (%d bytes, %s)", filePath, size, ctype)
		}
		return Reply{
			Status: 200,
			Head:   BuildResponse(200, nil, ctype, true, nil, &size),
		}, nil
	}

	f, err := os.Open(filePath)
	if err != nil {
		return Reply{}, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return Reply{}, err
	}
	size := info.Size()
	if loggers != nil {
		loggers.Debug("Serving %s (%d bytes, %s)", filePath, size, ctype)
	}
	return Reply{
		Status:   200,
		Head:     BuildResponse(200, nil, ctype, true, nil, &size),
		BodyFile: f,
		BodySize: size,
	}, nil
}

// RespondToGet determines the Reply for a GET or HEAD request target.
func RespondToGet(cfg Config, target string, headOnly bool, client string, loggers *Loggers) (Reply, error) {
	resolved, err := ResolvePath(cfg.Root, target)
	if err != nil {
		return Reply{}, err
	}
	if resolved == "" {
		if loggers != nil {
			loggers.Warn("Path traversal attempt from %s: %s", client, target)
		}
		return Reply{Status: 403, Head: ErrorResponse(403, headOnly)}, nil
	}

	if IsHidden(cfg.Root, resolved) {
		if loggers != nil {
			loggers.Debug("Hidden path requested: %s", resolved)
		}
		return Reply{Status: 404, Head: ErrorResponse(404, headOnly)}, nil
	}

	urlPath, query := SplitTarget(target)
	info, err := os.Stat(resolved)
	if err == nil && info.IsDir() {
		if !strings.HasSuffix(urlPath, "/") {
			stripped := strings.TrimLeft(urlPath, "/")
			location := "/"
			if stripped != "" {
				location = "/" + stripped + "/"
			}
			if query != "" {
				location += "?" + query
			}
			if loggers != nil {
				loggers.Debug("Redirecting directory request to %s", location)
			}
			return Reply{Status: 301, Head: RedirectResponse(location, headOnly)}, nil
		}

		indexPath := filepath.Join(resolved, "index.html")
		if idxInfo, idxErr := os.Stat(indexPath); idxErr == nil && idxInfo.Mode().IsRegular() &&
			!isHiddenEntry(indexPath) && IsInsideRoot(cfg.Root, resolveCandidatePath(indexPath)) {
			return serveFile(indexPath, headOnly, loggers)
		}

		if cfg.DirectoryListing {
			if loggers != nil {
				loggers.Debug("Generating directory listing for %s", resolved)
			}
			body, err := RenderDirectoryListing(cfg.Root, resolved, urlPath)
			if err != nil {
				return Reply{}, err
			}
			return Reply{
				Status: 200,
				Head:   BuildResponse(200, body, "text/html; charset=utf-8", headOnly, nil, nil),
			}, nil
		}

		if loggers != nil {
			loggers.Debug("Directory listing disabled, no index in %s", resolved)
		}
		return Reply{Status: 404, Head: ErrorResponse(404, headOnly)}, nil
	}

	if err == nil && info.Mode().IsRegular() && !strings.HasSuffix(urlPath, "/") {
		return serveFile(resolved, headOnly, loggers)
	}

	if loggers != nil {
		loggers.Debug("File not found: %s", resolved)
	}
	return Reply{Status: 404, Head: ErrorResponse(404, headOnly)}, nil
}

// StreamFile sends up to size bytes from src to dst in chunks of chunkSize bytes.
func StreamFile(dst net.Conn, src io.Reader, size int64, chunkSize int, loggers *Loggers) int64 {
	if size <= 0 || chunkSize <= 0 {
		return 0
	}
	var sent int64
	buf := make([]byte, chunkSize)
	for sent < size {
		toRead := int64(chunkSize)
		if remaining := size - sent; remaining < toRead {
			toRead = remaining
		}
		n, readErr := src.Read(buf[:toRead])
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				if loggers != nil {
					loggers.Debug("Error sending file after %d of %d bytes: %v", sent, size, writeErr)
				}
				return sent
			}
			sent += int64(n)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if sent < size && loggers != nil {
					loggers.Warn("File ended after %d of %d bytes", sent, size)
				}
				break
			}
			if loggers != nil {
				loggers.Warn("Error reading file after %d of %d bytes: %v", sent, size, readErr)
			}
			break
		}
		if n == 0 {
			if loggers != nil {
				loggers.Warn("File ended after %d of %d bytes", sent, size)
			}
			break
		}
	}
	return sent
}

func trySend(conn net.Conn, data []byte, loggers *Loggers) int64 {
	n, err := conn.Write(data)
	if err != nil {
		if loggers != nil {
			loggers.Debug("Could not send response: %v", err)
		}
		return int64(n)
	}
	return int64(n)
}

func clientHost(addr net.Addr) string {
	if addr == nil {
		return "-"
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err == nil && host != "" {
		return host
	}
	return addr.String()
}

// HandleConn serves a single client connection and closes it on return.
func HandleConn(conn net.Conn, cfg Config, loggers *Loggers) {
	start := time.Now()
	client := clientHost(conn.RemoteAddr())
	status := 500
	requestLine := "-"
	var sent int64
	var reply Reply

	defer func() {
		if reply.BodyFile != nil {
			_ = reply.BodyFile.Close()
		}
		_ = conn.Close()
		if loggers != nil {
			loggers.Access(client, requestLine, status, sent, time.Since(start))
		}
	}()

	if cfg.SocketTimeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(cfg.SocketTimeout))
	}

	raw, err := ReadRequestHead(conn, cfg.MaxHeaderBytes)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			if loggers != nil {
				loggers.Warn("Timeout waiting for request from %s", client)
			}
			if cfg.SocketTimeout > 0 {
				_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
			}
			status = 408
			sent = trySend(conn, ErrorResponse(408, false), loggers)
			return
		}
		if errors.Is(err, ErrHeadersTooLarge) {
			if loggers != nil {
				loggers.Warn("Bad request from %s: %v", client, err)
			}
			status = 400
			sent = trySend(conn, ErrorResponse(400, false), loggers)
			return
		}
		if loggers != nil {
			loggers.Debug("Connection error with %s: %v", client, err)
		}
		status = 0
		sent = 0
		return
	}

	if len(raw) == 0 {
		if loggers != nil {
			loggers.Debug("Client %s disconnected without sending data", client)
		}
		status = 0
		sent = 0
		return
	}

	method, target, version, headers, err := ParseRequest(raw)
	if err != nil {
		if loggers != nil {
			loggers.Warn("Bad request from %s: %v", client, err)
		}
		status = 400
		sent = trySend(conn, ErrorResponse(400, false), loggers)
		return
	}
	requestLine = fmt.Sprintf("%s %s", method, target)
	if loggers != nil {
		loggers.Debug("Parsed request: %s %s %s | headers=%v", method, target, version, headers)
	}

	if method != "GET" && method != "HEAD" {
		if loggers != nil {
			loggers.Info("Method not allowed from %s: %s", client, method)
		}
		reply = Reply{Status: 501, Head: ErrorResponse(501, false)}
	} else {
		rep, respErr := RespondToGet(cfg, target, method == "HEAD", client, loggers)
		if respErr != nil {
			if errors.Is(respErr, ErrNullByteInPath) {
				if loggers != nil {
					loggers.Warn("Bad request from %s: %v", client, respErr)
				}
				status = 400
				sent = trySend(conn, ErrorResponse(400, false), loggers)
				return
			}
			if errors.Is(respErr, fs.ErrPermission) {
				if loggers != nil {
					loggers.Warn("Permission denied for '%s' from %s: %v", requestLine, client, respErr)
				}
				status = 403
				sent = trySend(conn, ErrorResponse(403, false), loggers)
				return
			}
			if loggers != nil {
				loggers.Error("Unhandled error handling '%s' from %s: %v", requestLine, client, respErr)
			}
			status = 500
			sent = trySend(conn, ErrorResponse(500, false), loggers)
			return
		}
		reply = rep
	}

	status = reply.Status
	sent = trySend(conn, reply.Head, loggers)
	if int(sent) == len(reply.Head) && reply.BodyFile != nil {
		sent += StreamFile(conn, reply.BodyFile, reply.BodySize, cfg.FileBufferSize, loggers)
	}
}

// AcceptLoop accepts incoming TCP connections and dispatches them to bounded worker goroutines.
func AcceptLoop(listener net.Listener, cfg Config, loggers *Loggers, stop <-chan struct{}) {
	sem := make(chan struct{}, cfg.MaxWorkers)
	var wg sync.WaitGroup

	defer wg.Wait()

	for {
		select {
		case <-stop:
			return
		default:
		}

		if tcpListener, ok := listener.(*net.TCPListener); ok {
			_ = tcpListener.SetDeadline(time.Now().Add(AcceptPollInterval))
		}

		conn, err := listener.Accept()
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			select {
			case <-stop:
				return
			default:
				if loggers != nil {
					loggers.Debug("Accept stopped or errored: %v", err)
				}
				return
			}
		}

		select {
		case <-stop:
			_ = conn.Close()
			return
		case sem <- struct{}{}:
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { <-sem }()
				HandleConn(c, cfg, loggers)
			}(conn)
		}
	}
}

func run(args []string, getenv func(string) string, stdout io.Writer, sigCh <-chan os.Signal) int {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "."
	}
	cfg, cfgPath, found, err := LoadConfig(args, getenv, cwd)
	if err != nil {
		fmt.Fprintf(stdout, "Invalid configuration (%s): %v\nUsage: %s [port] [document_root]\n",
			cfgPath, err, filepath.Base(args[0]))
		return 1
	}

	loggers, err := NewLoggers(cfg, stdout)
	if err != nil {
		fmt.Fprintf(stdout, "Failed to initialize logging: %v\n", err)
		return 1
	}
	defer func() { _ = loggers.Close() }()

	if found {
		loggers.Info("Configuration loaded from %s", cfgPath)
	} else {
		loggers.Warn("Configuration file %s not found, using built-in defaults", cfgPath)
	}
	loggers.Debug("Effective configuration: %+v", cfg)

	if err := os.MkdirAll(cfg.Root, 0o755); err != nil {
		loggers.Error("Failed to create document root %s: %v", cfg.Root, err)
		return 1
	}

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		loggers.Error("Failed to listen on %s: %v", addr, err)
		return 1
	}

	listingState := "off"
	if cfg.DirectoryListing {
		listingState = "on"
	}
	loggers.Info("Serving %s at http://localhost:%d (%d threads max, directory listing %s)",
		cfg.Root, cfg.Port, cfg.MaxWorkers, listingState)
	loggers.Info("Console log level: %s | log files in %s", cfg.LogLevel, cfg.LogDir)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		AcceptLoop(listener, cfg, loggers, stop)
	}()

	<-sigCh
	loggers.Info("Shutting down, waiting for requests in progress...")
	close(stop)
	_ = listener.Close()
	<-done
	return 0
}

func main() {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	code := run(os.Args, lookupEnvWrapper(), os.Stdout, sigCh)
	os.Exit(code)
}

func (osLookupEnv) lookup(key string) string {
	v, _ := os.LookupEnv(key)
	return v
}

type osLookupEnv struct{}

func lookupEnvWrapper() func(string) string {
	return (osLookupEnv{}).lookup
}
