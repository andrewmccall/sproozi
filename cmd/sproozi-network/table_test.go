package main

import (
	"os/exec"
	"testing"
)

// exec.Cmd copies a non-file Stdout with io.Copy, which would use a promoted
// ReadFrom and skip the bounded Write.
func TestBoundedOutputHoldsItsLimitThroughExec(t *testing.T) {
	var output boundedOutput
	cmd := exec.Command("/bin/sh", "-c", "head -c 200000 /dev/zero")
	cmd.Stdout = &output
	if err := cmd.Run(); err == nil || len(output.Bytes()) > 64<<10 {
		t.Errorf("200000 bytes of output with a 64 KiB limit: err=%v kept=%d", err, len(output.Bytes()))
	}
}
