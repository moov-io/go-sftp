## v0.17.8 (Released 2026-12-31)

BUG FIXES

- client: close the remote file when an upload fails (#393)
- client: return the file info from `Open` (#394)
- mock: close the contents and return read errors in `MockClient.UploadFile` (#395)

BUILD

- Update `github.com/moov-io/base` to v0.69.4 (#392)
- Update GitHub Actions workflow dependencies (#391)

## v0.17.5 (Released 2026-12-17)

BUILD

- Update golang.org/x/crypto to v0.62.0. (#385)

## v0.17.4 (Released 2026-12-15)

IMPROVEMENTS

- client: wrap the sync error when the client uploads a file. (#382)

BUILD

- Update moov-io/base to v0.69.1. (#384)
- Suppress a false nilaway report in the test filesystem. (#383)

## v0.17.3 (Released 2026-12-11)

IMPROVEMENTS

- fix: when `OpenFile` fails after a denied parent `MkdirAll`, the returned error also includes the mkdir error, so callers still see `creating parent dir …`. That joined error can match both `fs.ErrNotExist` (from `OpenFile`) and `fs.ErrPermission` (from mkdir). A lost-connection mkdir error is not joined after a successful reconnect.
- test: a failed reconnect after a lost-connection error during parent-dir handling is returned so `UploadFile` stops. A server `SSH_FX_FAILURE` status still does not match `connectionLost` via `errors.Is`; only wrapped pkg/sftp sentinels reconnect.

## v0.17.2 (Released 2026-12-11)

IMPROVEMENTS

- fix: `UploadFile` still writes the file when Stat of the parent directory fails and MkdirAll is denied. Some servers report an existing directory as missing and reject mkdir of that path. Before this change the client returned `sftp: problem creating ... as parent dir` and never opened the file. A Stat or Mkdir error that reconnects the client is used for the next parent-dir call. A failed reconnect still stops the upload.
- fix: `UploadFile` retries Stat of the parent directory with a trailing slash after a miss, matching the older `filepath.Split` parent path.

## v0.17.1 (Released 2026-12-10)

BUILD

- Update the moov-io modules to the latest releases. (#379)

## v0.17.0 (Released 2026-12-10)

IMPROVEMENTS

- feat: add `ClientConfig.MaxConnectionAge` (default one hour). When a connection is older than this age, the next call opens a new connection, so that the server host key is checked again. Before this change, a client that kept one connection open did not see a host key that changed on the server. A negative value keeps the old behavior. (moov-io/achgateway#199)
- feat: export `ErrHostKeyMismatch`. The connection does not try again when the host key does not match.
- fix: close the SSH connection when the SFTP connection check fails before the client connects again. Before this change, the old SSH connection stayed open.
- fix: `Close` now locks the connection state and clears it, and also closes old connections that open `Reader` files use. `Close` does not wait for a call that holds the client lock. It stops a connection attempt that is in progress, and a call that was using the connection fails with an error and does not connect again.
- fix: `Ping` and `Reader` use the new connection when the connection is lost and the client connects again.
- fix: `ListFiles` uses the new connection when the connection is lost during `Getwd`.
- fix: `Timeout` now also limits the SSH handshake and SFTP setup after the handshake. Before this change, it limited only the TCP connection. SFTP setup after the SSH dial uses one `Timeout` for the subsystem and `NewClientPipe`.
- fix: `Open` is not interrupted when `MaxConnectionAge` passes during the copy. A file from `Reader` still closes after one more `MaxConnectionAge`. If an `Open` copy delays that close, the session is closed when the copy finishes if the extra age has already passed. Closing one `Reader` file does not close other `Reader` files on that session.
- fix: `Reader` and `Open` return an error when `Close` runs before they return the file, and they do not connect again. `Open` also returns that error if `Close` runs after the copy finishes. `Open` drops its copy hold before it waits for the remote file close.
- fix: `MaxConnectionAge` starts when the connect attempt starts, so SSH handshake and SFTP setup count toward the age.
- fix: `HostKeys` copies the pin list before it appends `HostPublicKey`, so two clients that share a `HostPublicKeys` slice do not race when they connect again.
- fix: do not wait 250ms after a successful SSH connection. The client waits only before it tries again.

BREAKING CHANGES

- `File.Contents` from `Reader` is not the concrete `*sftp.File` type anymore. It is a wrapper that keeps the same methods (for example `ReadAt`, `WriteTo`, `Seek` and `Stat`). Code that does a type assertion to `*sftp.File` must change.
- With the default `MaxConnectionAge`, the first call at or after one hour opens a new SSH connection and checks the host key again. An idle client does not reconnect in the background. On servers that allow only one session for each user, close `Reader` files before the age passes, or set a negative `MaxConnectionAge`.

BUILD

- fix(deps): update module golang.org/x/crypto to v0.61.0 (#378)
- chore(deps): update go toolchain directive to v1.27.5 (#376)

## v0.16.5 (Released 2026-12-02)

BUILD

- Update the Go dependencies to their latest versions, including moov-io/base v0.68.4

## v0.16.4 (Released 2026-11-23)

IMPROVEMENTS

- fix: match remote SFTP paths with POSIX `/` so ListFiles and uploads work from Windows clients
- test: run a real in-process SFTP server so the suite passes on Windows without Docker
- test: cover case-insensitive Windows filesystems and case-sensitive servers
- docs: document ListFiles case-insensitive matching, relative-dir Getwd limitation, absolute dirs outside Getwd, full-tree walk and unreadable-dir failures, ListFiles("/"), symlink walk, MaxConnections >= 1, host-key skip, MockClient differences, and Delete of a missing file
- test: local SFTP server covers layouts, empty dirs, upload-open-delete, case-sibling characterization of master's case-insensitive union, and permission-denied listings
- test: NewClient covers dial failures, auth and host-key errors, MaxConnections 0 against a live server, public-key auth, and retry after the first connect fails

BUILD

- ci: SFTP layouts job with `go test -race`
- ci: run the test suite on windows-latest
- makefile: wait-sftp with `nc -z`, drop broken `update` dependency on `test`

## v0.16.3 (Released 2026-11-18)

IMPROVEMENTS

- fix: only skip the directory that returned SkipDir in Walk (#363)

BUILD

- fix(deps): update module github.com/pkg/sftp to v1.13.12
- fix(deps): update module github.com/moov-io/base to v0.68.2
- fix(deps): update module golang.org/x/crypto to v0.59.0
- fix(deps): update module github.com/protonmail/go-crypto to v1.5.2
- fix(deps): update module github.com/stretchr/testify to v1.12.0
- chore(deps): update go toolchain directive to v1.27.4

## v0.16.2 (Released 2026-08-07)

BUILD

- chore(deps): bump github.com/moov-io/base to v0.62.1 (#324)
- fix(deps): update module github.com/pkg/sftp to v1.13.11 (#321)
- fix(deps): update module golang.org/x/crypto to v0.54.0 (#320)
- chore(deps): update go toolchain and dependencies

## v0.16.1 (Released 2025-09-17)

IMPROVEMENTS

- fix: nil check file descriptors after conn.Open
- chore: enable nilaway

BUILD

- fix(deps): update module github.com/moov-io/base to v0.57.1 (#283)
- fix(deps): update module golang.org/x/crypto to v0.42.0 (#282)

## v0.16.0 (Released 2025-03-28)

ADDITIONS

- Add configuration option: `SkipSyncAfterUpload`

BUILD

- fix(deps): update module github.com/pkg/sftp to v1.13.9 (#255)
- fix(deps): update module github.com/protonmail/go-crypto to v1.1.6 (#250)
- fix(deps): update module github.com/moov-io/base to v0.54.2 (#254)

## v0.15.1 (Released 2025-02-24)

IMPROVEMENTS

- fix: grab lock for entire ListFiles lifetime

BUILD

- fix(deps): update module golang.org/x/crypto to v0.35.0

## v0.15.0 (Released 2025-01-23)

This release of moov-io/go-ftp changes `Walk` to pass directories to `fs.WalkDirFunc`. Previous versions incorrectly mishandled `fs.SkipDir` and did not provide directories to callers.

IMPROVEMENTS

- fix: actually skip directories when SkipDir is returned by handler

BUILD

- chore(deps): update dependency go to v1.23.5 (#238)
- fix(deps): update module github.com/pkg/sftp to v1.13.7
- fix(deps): update module github.com/protonmail/go-crypto to v1.1.5 (#237)
- fix(deps): update module golang.org/x/crypto to v0.31.0 (#235)

## v0.14.0 (Released 2024-10-22)

ADDITIONS

- feat: add `HostPublicKeys` to support multiple host keys

BUILD

- fix(deps): update module github.com/prometheus/client_golang to v1.20.5

## v0.13.4 (Released 2024-10-07)

IMPROVEMENTS

- fix: add connection error trap for list/walk funcs

BUILD

- build(deps): bump google.golang.org/protobuf from 1.32.0 to 1.33.0
- chore(deps): update dependency go to v1.23.2
- fix(deps): update module github.com/moov-io/base to v0.51.1
- fix(deps): update module github.com/prometheus/client_golang to v1.20.2
- fix(deps): update module github.com/stretchr/testify to v1.9.0
- fix(deps): update module golang.org/x/crypto to v0.28.0

## v0.13.3 (Released 2024-02-01)

IMPROVEMENTS

- fix: if conn.Stat returns no file Delete is successful

BUILD

- fix(deps): update module github.com/moov-io/base to v0.48.5
- fix(deps): update module github.com/prometheus/client_golang to v1.18.0
- fix(deps): update module github.com/protonmail/go-crypto to v1
- fix(deps): update module golang.org/x/crypto to v0.18.0

## v0.13.2 (Released 2023-12-19)

BUILD

- build: update moov-io/base and golang.org/x/crypto

## v0.13.1 (Released 2023-11-08)

IMPROVEMENTS

- test: verify larger files (~10MB) can be streamed and read fully

BUILD

- fix(deps): update github.com/protonmail/go-crypto digest to afb1ddc
- fix(deps): update module github.com/moov-io/base to v0.48.0
- fix(deps): update module github.com/prometheus/client_golang to v1.17.0
- fix(deps): update module golang.org/x/crypto to v0.14.0

## v0.13.0 (Released 2023-09-13)

IMPROVEMENTS

- feat: detect connection errors and force a reconnect
- meta: stop writing warning to stdout

BUILD

- fix(deps): update module golang.org/x/crypto to v0.13.0

## v0.12.2 (Released 2023-08-30)

IMPROVEMENTS

- fix: use the connection() helper to check for network errors

## v0.12.1 (Released 2023-08-28)

IMPROVEMENTS

- fix: check walker error before stat calls
- fix: handle special case for listfiles

BUILD

- fix(deps): update github.com/protonmail/go-crypto digest to 3c4c8a2
- fix(deps): update module github.com/go-kit/kit to v0.13.0

## v0.12.0 (Released 2023-08-23)

IMPROVEMENTS

- fix(deps): update module github.com/moov-io/base to v0.46.0
- fix: clarify ListFiles returns case intensive matches but returns server case
- test: add "list and read" checks

## v0.11.1 (Released 2023-08-18)

IMPROVEMENTS

- fix: open files for writing when writing

## v0.11.0 (Released 2023-08-17)

IMPROVEMENTS

- feat: add an option to skip directory creation on upload
- fix: sync files after writing to ensure storage, return .Close() error

## v0.10.3 (Released 2023-08-15)

IMPROVEMENTS

- test: verify full path is returned, Walk skips directories

## v0.10.2 (Released 2023-08-14)

BUILD

- fix(deps): update module github.com/pkg/sftp to v1.13.6

## v0.10.1 (Released 2023-08-08)

BUILD

- build: use the latest stable Go release
- build: update golang.org/x/crypto to v0.12.0
- fix(deps): update github.com/protonmail/go-crypto digest to 5aa5874
- fix(deps): update module github.com/moov-io/base to v0.45.1

## v0.10.0 (Released 2023-06-15)

IMPROVEMENTS

- feat: make File comply with the fs.File interface

BUILD

- build(deps): bump github.com/cloudflare/circl from 1.1.0 to 1.3.3
- fix(deps): update module github.com/moov-io/base to v0.44.0
- fix(deps): update module github.com/prometheus/client_golang to v1.16.0
- fix(deps): update module github.com/stretchr/testify to v1.8.4
- fix(deps): update module golang.org/x/crypto to v0.10.0

## v0.9.1 (Released 2023-03-17)

IMPROVEMENTS

- feat: wrap errors with `%w` so callers can unwrap them

BUILD

- fix(deps): update github.com/protonmail/go-crypto digest to cb82d93
- fix(deps): update module github.com/stretchr/testify to v1.8.2
- fix(deps): update module golang.org/x/crypto to v0.7.0

## v0.9.0 (Released 2023-02-01)

ADDITIONS

- feat: add Reader() method to clients for streaming contents
- feat: add Walk function for traversing a directory

BUILD

- fix(deps): update github.com/protonmail/go-crypto digest to d1d05f4
- fix(deps): update module github.com/moov-io/base to v0.39.0
- fix(deps): update module github.com/prometheus/client_golang to v1.14.0
- fix(deps): update module github.com/stretchr/testify to v1.8.1
- fix(deps): update module golang.org/x/crypto to v0.5.0

## v0.8.6 (Released 2022-10-21)

BUILD

- fix(deps): update module github.com/moov-io/base to v0.36.0
- fix(deps): update module github.com/prometheus/client_golang to v1.13.0
- fix(deps): update github.com/protonmail/go-crypto digest to c6815a8
- fix(deps): update module golang.org/x/crypto to v0.1.0

## v0.8.5 (Released 2022-07-27)

BUILD

- fix(deps): update golang.org/x/crypto digest to 630584e
- fix(deps): update module github.com/moov-io/base to v0.33.0
- fix(deps): update module github.com/stretchr/testify to v1.8.0
- fix(deps): update module github.com/pkg/sftp to v1.13.5
- fix(deps): update github.com/protonmail/go-crypto digest to e85cedf

## v0.8.4 (Released 2022-05-19)

BUILD

- fix(deps): update github.com/protonmail/go-crypto digest to 88bb529
- fix(deps): update golang.org/x/crypto digest to 6f7dac9

## v0.8.3 (Released 2022-05-16)

IMPROVEMENTS

- fix: log names of files found in ListFiles instead of `*FileInfo`

BUILD

- fix(deps): update golang.org/x/crypto digest to 403b017

## v0.8.2 (Released 2022-05-12)

BUILD

- build: require minimum test coverage again
- build: update ProtonMail/go-crypto, moov-io/base, and golang.org/x/crypto
- fix: tweak for staticcheck

## v0.8.1 (Released 2022-05-02)

BUILD

- fix(deps): update golang.org/x/crypto digest to eb4f295

## v0.8.0 (Released 2022-04-14)

ADDITIONS

- feat: new config flag to skip chmod after uploading a file

## v0.7.0 (Released 2022-03-25)

ADDITIONS

- feat: include ModTime on every File instance

BUILD

- fix(deps): update golang.org/x/crypto digest to 2c7772b

## v0.6.2 (Released 2022-03-22)

IMPROVEMENTS

- fix: return err if set on mock client file upload

## v0.6.1 (Released 2022-02-16)

IMPROVEMENTS

- feat: list files without opening

## v0.6.0 (Released 2022-02-04)

BREAKING CHANGES

- feat: our File type no longer implements the fs.File interface

IMPROVEMENTS

- fix: only log on client startup, not connection init
- feat: add enhanced debugging statements
- fix: close file descriptor after list

## v0.5.2 (Released 2022-01-31)

BUG FIXES

- client: allow multiple authentication methods

BUILD

- Update golang.org/x/crypto commit hash to 198e437
- Update module github.com/prometheus/client_golang to v1.12.1

## v0.5.1 (Released 2022-01-27)

BUG FIXES

- fix: bugfix for Read

## v0.5.0 (Released 2022-01-27)

ADDITIONS

- feat: make our File type fs.File compatible

BUILD

- Update golang.org/x/crypto commit hash to aa10faf

## v0.4.0 (Released 2022-01-25)

IMPROVEMENTS

- client: support reading private keys with passphrases

## v0.3.0 (Released 2022-01-21)

- feat: export MockClient
- refactor: use testing.T's TempDir instead of ioutil

## v0.2.0 (Released 2022-01-19)

- Added GitHub actions workflow
- Added new Prometheus metrics

## v0.1.2 (Released 2022-01-12)

- Updated filepaths in mock client to match the actual SFTP client

## v0.1.1 (Released 2022-01-6)

- Configured renovate bot for dependency updates

## v0.1.0 (Released 2022-01-6)

- Initial release
