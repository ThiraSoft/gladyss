//go:build !linux

package main

import "syscall"

// baisserPriorite donne la priorité nice au processus entier, ce que fait
// setpriority hors de Linux. Une erreur est sans conséquence et ignorée.
func baisserPriorite(nice int) {
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, nice)
}
