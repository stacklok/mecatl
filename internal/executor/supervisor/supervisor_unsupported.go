//go:build !linux

package supervisor

import (
	"context"
	"io"
	"os"
	"time"

	"github.com/stacklok/mecatl/internal/executor/server/commands"
)

// SuperviseCommand reports that command supervision is Linux-only.
func SuperviseCommand(io.Reader, *os.File, *os.File, *os.File) error {
	return errCommandUnsupported
}

// CommandSupervisor refuses every command off Linux.
type CommandSupervisor struct{}

// NewCommandSupervisor returns a supervisor that refuses every command.
func NewCommandSupervisor([]string, []string, string) *CommandSupervisor {
	return &CommandSupervisor{}
}

// Start implements commands.Runner.
func (*CommandSupervisor) Start(
	context.Context, string, io.Writer, io.Writer,
) (commands.Process, error) {
	return nil, errCommandUnsupported
}

// ReapOrphans returns when ctx ends.
func (*CommandSupervisor) ReapOrphans(ctx context.Context, _ time.Duration) { <-ctx.Done() }
