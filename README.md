# laravel-go-mail-kit

[![Go Reference](https://pkg.go.dev/badge/github.com/kitze/laravel-go-mail-kit.svg)](https://pkg.go.dev/github.com/kitze/laravel-go-mail-kit)
[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

Unified Mailer interface, SMTP/Log/Failover transports, local-dev /_mail preview inbox, and branded HTML/text email templates for Laravel for Go.

Built for [Laravel for Go (`go.laravel.com`)](https://go.laravel.com).

## Installation

```bash
go get github.com/kitze/laravel-go-mail-kit
```

## Key Features

- Unified `Mailer` interface with `SMTPMailer`, `LogMailer`, `FailoverMailer`, and `MemoryInbox` implementations.
- Seamless adapters (`NewLaravelTransport`, `FromLaravelTransport`) bridging `go.laravel.com/mail` transports.
- Non-production `/_mail` local preview inbox with HTML/text inspection and attachment capture.
- Branded transactional HTML and plain-text email templates ready for auth, verification, and notifications.

## Quick Start

Register the package in your Laravel for Go `bootstrap/app.go`:

```go
package bootstrap

import (
	"github.com/kitze/laravel-go-mail-kit"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			mailkit.New(),
		},
	}
}

// Retrieve inside any handler or service:
// mailer := mailkit.From(r)
```

## Verification

```bash
go vet ./...
go test -race -count=1 ./...
```

## License

MIT — see [LICENSE](LICENSE).
