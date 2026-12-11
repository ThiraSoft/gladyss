package main

import (
	"os"
	"strconv"
	"syscall"
)

// baisserPriorite donne la priorité nice à chaque thread du processus : sous
// Linux elle est propre au thread, et un thread créé plus tard hérite de celle
// du thread qui le crée. Une erreur (priorité déjà plus basse, sans droit de la
// remonter) est sans conséquence et ignorée.
func baisserPriorite(nice int) {
	taches, err := os.ReadDir("/proc/self/task")
	if err != nil {
		_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, nice)
		return
	}
	for _, t := range taches {
		if tid, err := strconv.Atoi(t.Name()); err == nil {
			_ = syscall.Setpriority(syscall.PRIO_PROCESS, tid, nice)
		}
	}
}
