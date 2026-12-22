//go:build unix

package proc

import (
	"errors"
	"os/exec"
	"syscall"
)

// group is the process group the agent leads.
type group struct{ id int }

func (g *group) start(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	g.id = cmd.Process.Pid
	return nil
}

func (g *group) terminate() { _ = syscall.Kill(-g.id, syscall.SIGTERM) }
func (g *group) kill()      { _ = syscall.Kill(-g.id, syscall.SIGKILL) }
func (g *group) release()   {}

// gone: no process of the group is left. EPERM, which macOS answers for a group of zombies only,
// is taken for none.
func (g *group) gone() bool {
	err := syscall.Kill(-g.id, 0)
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM)
}
