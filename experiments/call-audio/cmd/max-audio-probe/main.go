package main

import (
	"context"
	"encoding/json"
	"io"
	"os"

	callaudio "github.com/nikolya-prodigy/mautrix-max-patched/experiments/call-audio"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "attach" {
		callaudio.Attach()
		return
	}
	var in callaudio.ProbeInput
	if json.NewDecoder(io.LimitReader(os.Stdin, 128<<10)).Decode(&in) != nil {
		return
	}
	if len(os.Args) > 1 {
		if len(os.Args) != 2 || os.Args[1] != "live" {
			return
		}
		c, err := callaudio.LiveSocket()
		if err != nil {
			return
		}
		defer c.Close()
		_ = json.NewEncoder(os.Stdout).Encode(callaudio.RunLive(context.Background(), in, c))
		return
	}
	_ = json.NewEncoder(os.Stdout).Encode(callaudio.RunProbe(context.Background(), in))
}
