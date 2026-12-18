# go-webserver

A multithreaded static HTTP/1.1 web server written in Go, using only the Go standard library. It is a Go implementation of the multithreaded static web server architecture, built to explore sockets, request parsing, concurrency, path safety, and resource lifecycle management.

This project is the Go counterpart of the multithreaded static web server family, alongside:

- [java-multithreaded-webserver](https://github.com/alfonsof/java-multithreaded-webserver) — Java implementation
- [python-multithreaded-webserver](https://github.com/alfonsof/python-multithreaded-webserver) — Python implementation

## Features

- Bounded worker goroutine pool (`max_workers`, 32 by default).
- Hand-written HTTP/1.1 request line and header parser.
- `GET` and `HEAD` methods; unsupported methods return `501 Not Implemented`.
- Static file serving with extension-based `Content-Type` detection and URL percent-decoding.
- Chunked streaming (`file_buffer_size`) so large files are not buffered whole in memory.
- Hidden files and directories (leading `.`) return `404 Not Found` and are excluded from listings.
- HTML directory listings when `index.html` is absent (configurable via `directory_listing`).
- `301 Moved Permanently` redirect when requesting a directory without a trailing slash, preserving query strings and preventing protocol-relative `//` redirects.
- Path traversal protection (`403 Forbidden`) and null-byte rejection (`400 Bad Request`).
- Connection deadline / timeout handling (`408 Request Timeout`) and header byte limit (`max_header_bytes`).
- Configuration via `webserver.ini` (`WEBSERVER_CONFIG`), `LOG_LEVEL`, and CLI arguments (`[port] [document_root]`).
- Separate server and access logs with size-based rotation and console output.
- Unit tests using Go's `testing` package with no external dependencies.

## Requirements

- Go 1.22 or later.
- No external dependencies.

## Usage

```bash
go run . [port] [document_root]
````
Both arguments are optional and override the values in `webserver.ini` (see [Configuration](#configuration)). If the document root does not exist, it is created.

Example:

```bash
go run . 9090 www
````

You can compile the Go package in the current directory (module webserver) and its dependencies into a single native executable binary in the working directory (for example, webserver.exe on Windows or webserver on Linux/macOS).

```bash
go build .
````

The repository includes a sample `www/index.html`, so it works right after cloning.

Open <http://localhost:9090> in your browser. Press `Ctrl+C` to stop the server.

## Configuration

Settings live in `webserver.ini`, next to `webserver.py`, and are read with the standard library's `configparser`:

```ini
[server]
host = 0.0.0.0
port = 9090
document_root = www
directory_listing = yes
max_workers = 32
socket_timeout = 10
max_header_bytes = 16384
file_buffer_size = 65536

[logging]
level = INFO
directory = logs
max_bytes = 5242880
backup_count = 5
```

Priority, highest first:

1. Command-line arguments (`port` and `document_root`).
2. The `LOG_LEVEL` environment variable (log level only).
3. `webserver.ini`.
4. Built-in defaults, used for any missing key or if the file does not exist.

`directory_listing` accepts `yes`/`no`, `y`/`n`, `true`/`false`, `on`/`off` or `1`/`0`. Relative paths in the file are resolved from the directory containing it, while paths given on the command line are relative to the current directory. Set `WEBSERVER_CONFIG=/path/to/other.ini` to load a different file. Invalid values (for example, a non-numeric port) stop the server at startup with an error message.

## Logging

Logging is configured with `logging.config.dictConfig` (see `setup_logging()` in `webserver.py`). On startup the server creates the log directory (`logs/` next to `webserver.py` by default, git-ignored) and writes to:

| Destination | Level | Content |
|---|---|---|
| Console | `INFO` by default | Access lines and server events |
| `logs/webserver.log` | `DEBUG` | Detailed server log: connections, parsed headers, resolved files, warnings and errors with stack traces |
| `logs/access.log` | `INFO` | One line per request: client, request, status, bytes sent and elapsed time |

Every line includes the worker thread name, and the detailed log also includes the function and line number. Rotation size and number of backups are set in `webserver.ini` (defaults: 5 MB and 5 backups).

To see everything on the console, set the `LOG_LEVEL` environment variable (it overrides `[logging] level`):

```bash
LOG_LEVEL=DEBUG python webserver.py
# Windows PowerShell
$env:LOG_LEVEL = "DEBUG"; python webserver.py
```

Example `logs/access.log`:

```
2026-12-01 22:17:22.316 | ThreadPoolExecutor-0_0 | 127.0.0.1 "GET /" 200 860B 139.2ms
2026-12-01 22:17:22.318 | ThreadPoolExecutor-0_1 | 127.0.0.1 "GET /missing" 404 185B 1.3ms
```

## Quick tests

```bash
# Normal request (200 - OK)
curl -i http://localhost:9090/

# Headers only (200 - OK)
curl -I http://localhost:9090/

# Not valid characters (400 - Bad Request)
curl -i http://localhost:9090/file%00.txt

# Path traversal attempt (403 - Forbidden)
curl -i --path-as-is http://localhost:9090/../../etc/passwd

# Missing file (404 - Not Found)
curl -i http://localhost:9090/does-not-exist.html

# Hidden file (404 - Not Found)
curl -i http://localhost:9090/.hidden-file

# Directory listing (a directory without index.html)
curl -i http://localhost:9090/test-files/

# Directory listing (a directory without index.html) redirect without trailing slash (301 - Moved Permanently) 
curl -i http://localhost:9090/test-files

# Request timeout (408): send an incomplete request and wait for socket_timeout seconds
python -c "import socket; s = socket.create_connection(('localhost', 9090)); s.sendall(b'GET / HTTP/1.1\r\nHost: x'); print(s.recv(1024).decode())"

# Not Implemented (501)
curl -i -X POST http://localhost:9090/
```

## Running the Test

The tests use only Go's `testing` package with no external dependencies. From the repository root:

```bash
go test -v ./...
```

## License

This code is released under the MIT License. See LICENSE file.