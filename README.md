[![Moov Banner Logo](https://user-images.githubusercontent.com/20115216/104214617-885b3c80-53ec-11eb-8ce0-9fc745fb5bfc.png)](https://github.com/moov-io)

<p align="center">
  <a href="https://slack.moov.io/">Community</a>
  ·
  <a href="https://moov.io/blog/">Blog</a>
  <br>
  <br>
</p>

[![GoDoc](https://godoc.org/github.com/moov-io/go-sftp?status.svg)](https://godoc.org/github.com/moov-io/go-sftp)
[![Build Status](https://github.com/moov-io/go-sftp/workflows/Go/badge.svg)](https://github.com/moov-io/go-sftp/actions)
[![Go Report Card](https://goreportcard.com/badge/github.com/moov-io/go-sftp)](https://goreportcard.com/report/github.com/moov-io/go-sftp)
[![Apache 2 License](https://img.shields.io/badge/license-Apache2-blue.svg)](https://raw.githubusercontent.com/moov-io/go-sftp/master/LICENSE)
[![Slack Channel](https://img.shields.io/badge/Slack-Moov-e01563)](https://slack.moov.io/)
[![Twitter](https://img.shields.io/twitter/follow/moov?style=social)](https://twitter.com/moov?lang=en)

# moov-io/go-sftp

Moov's mission is to give developers an easy way to create and integrate bank processing into their own software products. Our open source projects are each focused on solving a single responsibility in financial services and designed around performance, scalability, and ease of use.

moov-io/go-sftp provides a simple [SFTP client](https://pkg.go.dev/github.com/moov-io/go-sftp#Client) for uploading, listing, and opening files on an SFTP server.

This project requires **Go 1.26 or higher**. See `go.mod` for the current `toolchain` version.

The package name is `go_sftp`, so import it with an alias:

```go
import (
    "io"
    "strings"

    "github.com/moov-io/base/log"
    gosftp "github.com/moov-io/go-sftp"
)

func main() {
    client, err := gosftp.NewClient(log.NewDefaultLogger(), &gosftp.ClientConfig{
        Hostname:       "sftp.example.com:22",
        Username:       "alice",
        Password:       "correct-horse",
        MaxConnections: 1,
        HostPublicKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPZ3WQItO2r2wfGrjedz9LGwlLFgIUM6GbIpBKvaxiSz"},
    })
    if err != nil {
        // client may still be non-nil; later calls will retry the connection
        panic(err)
    }
    defer client.Close()

    // Relative named dirs such as "outbox" only list correctly when Getwd is "/".
    files, err := client.ListFiles("outbox")
    if err != nil {
        panic(err)
    }

    for _, path := range files {
        file, err := client.Reader(path)
        if err != nil {
            panic(err)
        }
        // ... read file.Contents, then file.Close()
        file.Close()
    }

    err = client.UploadFile("inbox/ppd.ach", io.NopCloser(strings.NewReader("file contents")))
    if err != nil {
        panic(err)
    }

    err = client.Delete("outbox/processed.ach")
    if err != nil {
        panic(err)
    }
}
```

A nil logger is allowed. `MaxConnections` must be >= 1. Leaving it at zero (or a negative value) makes `NewClient` return a non-nil Client and an error from pkg/sftp after SSH connects: `sftp: sftp connect: n must be greater or equal to 1`. The caller's `ClientConfig` is not mutated.

```go
type Client interface {
	Ping() error
	Close() error

	Open(path string) (*File, error)
	Reader(path string) (*File, error)

	Delete(path string) error
	UploadFile(path string, contents io.ReadCloser) error

	ListFiles(dir string) ([]string, error)
	Walk(dir string, fn fs.WalkDirFunc) error
}
```

`ListFiles` returns the files in `dir` (not subdirectories; use `Walk` for a recursive listing). Matching is case-insensitive, and results keep the server's spelling. On a case-sensitive server that has sibling directories differing only by case (for example `Inbound` and `inbound`), a listing of either directory can include files from all of them.

Named relative directories such as `"outbox"` are resolved by walking from `Getwd` with a glob of the form `[/?]<dir>/*`. That only lists correctly when `Getwd` is `/` (typical of chroot servers). On a nested home directory the same call returns an empty list with no error. Absolute directories work only when they are under `Getwd`; an absolute path outside `Getwd` returns an empty list and no error. `ListFiles("/")` lists the working directory (not the real filesystem root) and prefixes results with `/`. Symlinked directories are not followed.

ListFiles walks the entire tree under `Getwd`, so cost grows with the whole tree, and one unreadable directory anywhere under `Getwd` makes every ListFiles call fail (for example `listing ... failed: permission denied`).

`Delete` returns nil if the file does not exist.

The library also includes a [mock client implementation](https://pkg.go.dev/github.com/moov-io/go-sftp#MockClient) which uses a local filesystem temporary directory for testing. `NewMockClient` requires a `*testing.T` and is intended for tests. The mock differs from the real client in a few ways: `Open`/`Reader` set `Filename` to the base name of the path; `Delete` of a missing file returns an error; `ListFiles` includes directory entries, returns paths joined with dir, and creates dir with MkdirAll (errors ignored).

## Security / host keys

If `HostPublicKey` and `HostPublicKeys` are both empty, the client skips host-key verification (`ssh.InsecureIgnoreHostKey`). A warning is logged when the logger is non-nil. For any server that moves ACH or other financial files, pin the host key.

`HostPublicKeys` accepts one key per slice element, in one of these formats:

- an `authorized_keys` line
- a line that `ssh-keyscan` prints (`known_hosts` format, with the host name first)
- a base64-encoded key

A server can have more than one host key, for example an RSA key and an Ed25519 key. During the handshake, the server selects one of its host keys. If the selected key is not in `HostPublicKeys`, the connection fails with `ErrHostKeyMismatch`. Pin every host key of the server. `ssh-keyscan` without `-t` prints the host keys of the server. Copy each line that is not a comment (`#`).

```bash
ssh-keyscan sftp.example.com
```

```go
cfg := &gosftp.ClientConfig{
    Hostname:       "sftp.example.com:22",
    Username:       "alice",
    Password:       "correct-horse",
    MaxConnections: 1,
    // Pin every host key of the server. This line is an example.
    HostPublicKeys: []string{
        "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPZ3WQItO2r2wfGrjedz9LGwlLFgIUM6GbIpBKvaxiSz",
    },
}
```

The deprecated `HostPublicKey` field is still honored and merged into `HostPublicKeys`.

### Host key checks on long-lived clients

The SSH library checks the host key in the first key exchange of a connection, and again in a later key exchange (rekey) only if the server presents a different host key. A server that changes its host key can keep the old key on a connection that is open, so a client that keeps one connection open can keep using the old key. Thus the client uses one connection for at most `MaxConnectionAge` (default one hour). After that time, the next call opens a new connection and checks the host key again. If the key does not match, the call returns an error that matches `gosftp.ErrHostKeyMismatch` with `errors.Is`. The client does not go back to the old connection.

- The age starts when the client starts to connect, including the SSH handshake and SFTP setup. It is not an idle timeout.
- A call that is in progress is not interrupted. That includes `Open` while it copies the file. On a server that allows only one session for each user, that copy can cause the next connection to fail until it finishes. Overlapping `Open` copies that last longer than `MaxConnectionAge` can keep more than one old connection until those copies finish.
- A file from `Reader` that is open when the age passes keeps its old connection until the file closes. If the file is still open, the client closes that connection at the first call after one more `MaxConnectionAge`, or at `Close`. If an `Open` copy still uses that connection at the later call, the connection stays open for the copy. When the copy finishes after that extra age, the connection is closed even if a `Reader` file is still open. There is no background timer. Close `Reader` files when you are done with them. Some servers allow only one session for each user, and a file that you keep open can cause the next connection to fail.
- Set `MaxConnectionAge` to a negative value to keep one connection until it fails, which is the behavior before v0.17.0.

## Project status

moov-io/go-sftp is actively used in production environments. Please star the project if you are interested in its progress. Please let us know if you encounter any bugs/unclear documentation or have feature suggestions by opening up an issue or pull request. Thanks!

## Getting help

| channel                                                     | info                                                                                                                                    |
|-------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------|
| Twitter [@moov](https://twitter.com/moov)	                  | You can follow Moov.io's Twitter feed to get updates on our project(s). You can also tweet us questions or just share blogs or stories. |
| [GitHub Issue](https://github.com/moov-io/go-sftp/issues)   | If you are able to reproduce a problem please open a GitHub Issue under the specific project that caused the error.                     |
| [moov-io slack](https://slack.moov.io/)                     | Join our slack channel (`#infra`) to have an interactive discussion about the development of the project.                                          |

## Supported and tested platforms

- 64-bit Linux (Ubuntu, Debian), macOS, and Windows

## Contributing

Yes please! Please review our [Contributing guide](CONTRIBUTING.md) and [Code of Conduct](https://github.com/moov-io/moov-slack-code-of-conduct) to get started!

See [Golang's install instructions](https://go.dev/doc/install) for help setting up Go. You can download the source code and we offer [tagged and released versions](https://github.com/moov-io/go-sftp/releases/latest) as well. We highly recommend you use a tagged release for production.

### Releasing

To make a release of go-sftp simply open a pull request with `CHANGELOG.md` updated with the next version number and details. You'll also need to push the tag (i.e. `git push origin v1.0.0`) to origin in order for CI to make the release.

### Testing

Tests start in-process SSH+SFTP servers, so `go test ./...` works on Linux, macOS, and Windows without Docker. One server uses the host filesystem (case-insensitive on Windows); another is in-memory and always case-sensitive.

`go test -short ./...` skips tests that talk to the fixture server and to OpenSSH on `127.0.0.1:2222`.

`make setup` starts [atmoz/sftp](https://github.com/atmoz/sftp) via Docker Compose. `make setup` needs Docker Compose and `bash`. It uses `bash` to check that the server accepts connections. When that container is listening on `127.0.0.1:2222`, the suite also runs against OpenSSH. Linux CI starts it; Windows CI relies on the in-process servers.

```
make setup    # starts atmoz/sftp via docker compose
go test ./...
make teardown
```

`make test` runs `go test` with coverage. `make check` downloads the Moov lint script and needs network access.

## License

Apache License 2.0 - See [LICENSE](LICENSE) for details.
