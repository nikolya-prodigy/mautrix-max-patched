//go:build cgo && libopus

package main

import (
	"context"
	callaudio "github.com/nikolya-prodigy/mautrix-max-patched/experiments/call-audio"
	"os"
)

func main() {
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "live" {
			os.Exit(1)
		}
		c, err := callaudio.LiveSocket()
		if err != nil {
			os.Exit(1)
		}
		defer c.Close()
		if callaudio.RunLiveLink(context.Background(), os.Stdin, os.Stdout, c) != nil {
			os.Exit(1)
		}
		return
	}
	if callaudio.RunLocalLink(context.Background(), os.Stdin, os.Stdout) != nil {
		os.Exit(1)
	}
}
