package power

import (
	"os"
	"os/exec"
	"strconv"
)

func inhibit(string) (func(), error) {
	// -w: it ends with us even when we are killed
	cmd := exec.Command("caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}, nil
}
