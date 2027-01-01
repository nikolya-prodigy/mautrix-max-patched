package main

import (
	"context"
	"encoding/json"
	"io"
	"os"

	callaudio "github.com/nikolya-prodigy/mautrix-max-patched/experiments/call-audio"
)

func main() {
	var in callaudio.ProbeInput
	if json.NewDecoder(io.LimitReader(os.Stdin, 128<<10)).Decode(&in) != nil {
		return
	}
	_ = json.NewEncoder(os.Stdout).Encode(callaudio.RunProbe(context.Background(), in))
}
