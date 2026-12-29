package engine

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// SandboxCommand is the hidden subcommand under which this program restricts itself and then
// becomes the tool: convert sandbox <source> <workdir> <tool> [args...]
const SandboxCommand = "sandbox"

// Sandbox only returns on failure.
func Sandbox(args []string) error {
	if len(args) < 3 {
		return errors.New("usage: sandbox <source> <workdir> <tool> [args...]")
	}
	if err := restrict(args[0], args[1]); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	return syscall.Exec(args[2], args[2:], os.Environ())
}
