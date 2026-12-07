//go:build unix

package survivor

import "syscall"

// lowerPriority lets the API and Torii run ahead of a long verification on
// the Machine's single CPU. It is best-effort.
func lowerPriority(pid int) {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, pid, 10)
}
