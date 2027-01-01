//go:build cgo && libopus

package main

import (
	"context"
	callaudio "github.com/nikolya-prodigy/mautrix-max-patched/experiments/call-audio"
	"os"
)

func main() {
	if callaudio.RunLocalLink(context.Background(), os.Stdin, os.Stdout) != nil {
		os.Exit(1)
	}
}
