package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
	"errors"
	"path/filepath"
)

func splitHTTPResponse(raw []byte) (statusLine string, headers map[string]string, body []byte) {
	headBytes, bodyBytes, _ := bytes.Cut(raw, []byte("\r\n\r\n"))
	lines := strings.Split(string(headBytes), "\r\n")
	headers = map[string]string{}
	for _, line := range lines[1:] {
		k, v, ok := strings.Cut(line, ":")
		if ok {
			headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return lines[0], headers, bodyBytes
}

func setupTestRoot(t *testing.T) (string, Config) {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "www")

	for _, dir := range []string{
		filepath.Join(root, "docs"),
		filepath.Join(root, "empty", "sub"),
		filepath.Join(root, ".git"),
		filepath.Join(root, "empty", ".hdir"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	files := map[string]string{
		filepath.Join(root, "index.html"):            "<h1>hi</h1>",
		filepath.Join(root, "style.css"):             "body{}",
		filepath.Join(root, "data.unknownext"):       "raw",
		filepath.Join(root, "docs", "index.html"):    "docs index",
		filepath.Join(root, "empty", "b.txt"):        "bb",
		filepath.Join(root, "empty", "A.txt"):        "a",
		filepath.Join(root, "empty", "my file.txt"):  "spaced",
		filepath.Join(root, "empty", "r&d.txt"):      "rd",
		filepath.Join(root, ".hidden.txt"):           "hidden",
		filepath.Join(root, ".git", "config"):        "[core]",
		filepath.Join(root, "docs", ".secret"):       "secret",
		filepath.Join(root, "empty", ".hiddenfile"):  "h",
		filepath.Join(root, "empty", ".hdir", "in.txt"): "inside",
		filepath.Join(base, "secret.txt"):            "secret",
	}
	for p, content := range files {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	bigData := bytes.Repeat([]byte("0123456789abcdef"), 19200) // 307,200 bytes
	if err := os.WriteFile(filepath.Join(root, "big.bin"), bigData, 0o644); err != nil {
		t.Fatal(err)
	}

	resolvedRoot := resolvePathFromBase(base, root)
	cfg := Config{
		Host:             "127.0.0.1",
		Port:             0,
		Root:             resolvedRoot,
		DirectoryListing: true,
		MaxWorkers:       4,
		SocketTimeout:    2 * time.Second,
		MaxHeaderBytes:   16384,
		FileBufferSize:   65536,
		LogLevel:         "INFO",
		LogDir:           filepath.Join(base, "logs"),
		LogMaxBytes:      1024 * 1024,
		LogBackups:       1,
	}
	return resolvedRoot, cfg
}

func TestParseRequest(t *testing.T) {
	raw := []byte("GET /index.html HTTP/1.1\r\nHost: localhost\r\nUser-Agent:  curl/8  \r\n\r\n")
	method, target, version, headers, err := ParseRequest(raw)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if method != "GET" || target != "/index.html" || version != "HTTP/1.1" {
		t.Fatalf("unexpected request line: %q %q %q", method, target, version)
	}
	if headers["host"] != "localhost" || headers["user-agent"] != "curl/8" {
		t.Fatalf("unexpected headers: %+v", headers)
	}

	_, _, _, headers2, err := ParseRequest([]byte("GET / HTTP/1.1\r\nCONTENT-Type: a/b\r\nnot a header\r\n\r\n"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if headers2["content-type"] != "a/b" || len(headers2) != 1 {
		t.Fatalf("unexpected headers2: %+v", headers2)
	}

	for _, bad := range [][]byte{[]byte(""), []byte("GET /\r\n\r\n"), []byte("garbage\r\n\r\n"), []byte("GET / HTTP/1.1 extra\r\n\r\n")} {
		if _, _, _, _, err := ParseRequest(bad); err == nil {
			t.Errorf("expected error for request line %q", bad)
		}
	}
}

func TestBuildResponse(t *testing.T) {
	statusLine, headers, body := splitHTTPResponse(BuildResponse(200, []byte("hello"), "text/plain", false, nil, nil))
	if statusLine != "HTTP/1.1 200 OK" {
		t.Errorf("got status line %q", statusLine)
	}
	if headers["content-length"] != "5" || headers["content-type"] != "text/plain" || headers["connection"] != "close" {
		t.Errorf("unexpected headers: %+v", headers)
	}
	if string(body) != "hello" {
		t.Errorf("got body %q", body)
	}

	_, headHeaders, headBody := splitHTTPResponse(BuildResponse(200, []byte("hello"), "text/plain", true, nil, nil))
	if headHeaders["content-length"] != "5" || len(headBody) != 0 {
		t.Errorf("expected length 5 and empty body for HEAD, got %q and %q", headHeaders["content-length"], headBody)
	}

	streamLen := int64(12345)
	_, streamHeaders, _ := splitHTTPResponse(BuildResponse(200, nil, "application/octet-stream", true, nil, &streamLen))
	if streamHeaders["content-length"] != "12345" {
		t.Errorf("expected content-length 12345, got %q", streamHeaders["content-length"])
	}

	redLine, redHeaders, redBody := splitHTTPResponse(RedirectResponse("/docs/", false))
	if redLine != "HTTP/1.1 301 Moved Permanently" || redHeaders["location"] != "/docs/" {
		t.Errorf("unexpected redirect: %q %+v", redLine, redHeaders)
	}
	if redHeaders["content-length"] != fmt.Sprintf("%d", len(redBody)) {
		t.Errorf("mismatched redirect length")
	}

	for code, reason := range StatusPhrases {
		line, errHeaders, errBody := splitHTTPResponse(ErrorResponse(code, false))
		wantLine := fmt.Sprintf("HTTP/1.1 %d %s", code, reason)
		if line != wantLine {
			t.Errorf("code %d: got %q, want %q", code, line, wantLine)
		}
		if errHeaders["content-length"] != fmt.Sprintf("%d", len(errBody)) {
			t.Errorf("code %d: content-length mismatch", code)
		}
	}
}

func TestResolvePathAndHidden(t *testing.T) {
	root, _ := setupTestRoot(t)

	got, err := ResolvePath(root, "/")
	if err != nil || got != root {
		t.Fatalf("got (%q, %v), want (%q, nil)", got, err, root)
	}

	got, err = ResolvePath(root, "/style.css?v=1#top")
	if err != nil || got != filepath.Join(root, "style.css") {
		t.Fatalf("got (%q, %v)", got, err)
	}

	got, err = ResolvePath(root, "/docs/../style.css")
	if err != nil || got != filepath.Join(root, "style.css") {
		t.Fatalf("allowed dotdot failed: (%q, %v)", got, err)
	}

	for _, trav := range []string{"/../secret.txt", "/docs/../../secret.txt", "/%2e%2e/secret.txt", "/docs/..%2f..%2fsecret.txt"} {
		res, err := ResolvePath(root, trav)
		if err != nil || res != "" {
			t.Errorf("expected traversal rejected for %q, got (%q, %v)", trav, res, err)
		}
	}

	if _, err := ResolvePath(root, "/index.html%00.png"); !errors.Is(err, ErrNullByteInPath) {
		t.Errorf("expected ErrNullByteInPath, got %v", err)
	}

	if IsHidden(root, root) || IsHidden(root, filepath.Join(root, "docs", "index.html")) {
		t.Errorf("expected visible paths not hidden")
	}
	for _, h := range []string{
		filepath.Join(root, ".hidden.txt"),
		filepath.Join(root, ".git", "config"),
		filepath.Join(root, "docs", ".secret"),
		filepath.Join(root, "empty", ".hdir", "in.txt"),
	} {
		if !IsHidden(root, h) {
			t.Errorf("expected %q to be hidden", h)
		}
	}
}

func TestFormatSizeAndDirectoryListing(t *testing.T) {
	root, _ := setupTestRoot(t)

	cases := map[int64]string{
		0:               "0 B",
		1023:            "1023 B",
		1024:            "1.0 KB",
		1536:            "1.5 KB",
		5 * 1024 * 1024: "5.0 MB",
	}
	for n, want := range cases {
		if got := FormatSize(n); got != want {
			t.Errorf("FormatSize(%d) = %q, want %q", n, got, want)
		}
	}

	listing, err := RenderDirectoryListing(root, filepath.Join(root, "empty"), "/empty/")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	htmlStr := string(listing)
	if !strings.Contains(htmlStr, "Index of /empty/") || !strings.Contains(htmlStr, `href="../"`) {
		t.Errorf("missing expected listing markers: %s", htmlStr)
	}
	if strings.Contains(htmlStr, ".hiddenfile") || strings.Contains(htmlStr, ".hdir") {
		t.Errorf("hidden entries should not appear in listing: %s", htmlStr)
	}
	if !strings.Contains(htmlStr, ">r&amp;d.txt<") || !strings.Contains(htmlStr, `href="my%20file.txt"`) {
		t.Errorf("escaping or percent-encoding missing: %s", htmlStr)
	}
}

func TestStreamFile(t *testing.T) {
	serverSide, clientSide := net.Pipe()
	defer func() { _ = clientSide.Close() }()

	var received bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(&received, clientSide)
	}()

	src := bytes.NewReader(bytes.Repeat([]byte("a"), 2500))
	sent := StreamFile(serverSide, src, 2500, 1000, nil)
	_ = serverSide.Close()
	<-done

	if sent != 2500 || received.Len() != 2500 {
		t.Fatalf("sent=%d, received=%d", sent, received.Len())
	}
}

func TestLoadConfig(t *testing.T) {
	tmp := t.TempDir()
	envLookup := func(k string) string {
		if k == "WEBSERVER_CONFIG" {
			return filepath.Join(tmp, "missing.ini")
		}
		return ""
	}

	cfg, _, found, err := LoadConfig([]string{"webserver"}, envLookup, tmp)
	if err != nil || found {
		t.Fatalf("expected default config with found=false, got found=%v err=%v", found, err)
	}
	if cfg.Port != 9090 || cfg.MaxWorkers != 32 || !cfg.DirectoryListing {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}

	iniPath := filepath.Join(tmp, "webserver.ini")
	iniBody := "[server]\nport = 8123\ndirectory_listing = n\nmax_workers = 4\n[logging]\nlevel = warning\n"
	if err := os.WriteFile(iniPath, []byte(iniBody), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg2, _, found2, err := LoadConfig([]string{"webserver", "9300"}, func(k string) string {
		switch k {
		case "WEBSERVER_CONFIG":
			return iniPath
		case "LOG_LEVEL":
			return "debug"
		default:
			return ""
		}
	}, tmp)
	if err != nil || !found2 {
		t.Fatalf("unexpected error or found=%v: %v", found2, err)
	}
	if cfg2.Port != 9300 || cfg2.DirectoryListing || cfg2.MaxWorkers != 4 || cfg2.LogLevel != "DEBUG" {
		t.Fatalf("unexpected overridden config: %+v", cfg2)
	}

	if _, _, _, err := LoadConfig([]string{"webserver", "abc"}, envLookup, tmp); err == nil {
		t.Errorf("expected error for invalid port CLI arg")
	}
}

func TestHandleConnEndToEnd(t *testing.T) {
	_, cfg := setupTestRoot(t)
	loggers, err := NewLoggers(cfg, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = loggers.Close() }()

	doReq := func(raw string) []byte {
		serverSide, clientSide := net.Pipe()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			HandleConn(serverSide, cfg, loggers)
		}()
		_, _ = clientSide.Write([]byte(raw))
		out, _ := io.ReadAll(clientSide)
		_ = clientSide.Close()
		wg.Wait()
		return out
	}

	line, hdrs, body := splitHTTPResponse(doReq("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	if line != "HTTP/1.1 200 OK" || string(body) != "<h1>hi</h1>" || !strings.HasPrefix(hdrs["content-type"], "text/html") {
		t.Fatalf("unexpected GET / response: %q %+v %q", line, hdrs, body)
	}

	headLine, headHdrs, headBody := splitHTTPResponse(doReq("HEAD / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	if headLine != "HTTP/1.1 200 OK" || headHdrs["content-length"] != "11" || len(headBody) != 0 {
		t.Fatalf("unexpected HEAD / response: %q %+v %q", headLine, headHdrs, headBody)
	}

	redLine, redHdrs, _ := splitHTTPResponse(doReq("GET /docs?x=1 HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	if redLine != "HTTP/1.1 301 Moved Permanently" || redHdrs["location"] != "/docs/?x=1" {
		t.Fatalf("unexpected redirect: %q %+v", redLine, redHdrs)
	}

	travLine, _, _ := splitHTTPResponse(doReq("GET /../secret.txt HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	if travLine != "HTTP/1.1 403 Forbidden" {
		t.Fatalf("expected 403, got %q", travLine)
	}

	notFoundLine, _, _ := splitHTTPResponse(doReq("GET /.hidden.txt HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	if notFoundLine != "HTTP/1.1 404 Not Found" {
		t.Fatalf("expected 404 for hidden file, got %q", notFoundLine)
	}

	notImplLine, _, _ := splitHTTPResponse(doReq("POST / HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	if notImplLine != "HTTP/1.1 501 Not Implemented" {
		t.Fatalf("expected 501 for POST, got %q", notImplLine)
	}

	badLine, _, _ := splitHTTPResponse(doReq("garbage\r\n\r\n"))
	if badLine != "HTTP/1.1 400 Bad Request" {
		t.Fatalf("expected 400 for malformed request line, got %q", badLine)
	}
}