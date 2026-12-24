package main

import (
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// linux est le bureau KDE sous Wayland.
type linux struct {
	*wayland
	*kde
	evenements chan evenement
	fermer     sync.Once
}

func ouvrirSysteme() (systeme, error) {
	l := &linux{evenements: make(chan evenement, 256)}
	var ferme bool
	var mu sync.Mutex
	envoyer := func(e evenement) {
		mu.Lock()
		defer mu.Unlock()
		if ferme {
			return
		}
		if e.genre < 0 { // la connexion est perdue
			ferme = true
			close(l.evenements)
			return
		}
		select {
		case l.evenements <- e:
		default: // personne ne lit plus
		}
	}
	var err error
	if l.wayland, err = ouvrirWayland(envoyer); err != nil {
		return nil, err
	}
	if l.kde, err = ouvrirKDE(envoyer); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *linux) Evenements() <-chan evenement { return l.evenements }

func (l *linux) Fermer() { l.fermer.Do(l.kde.Close) }

func (l *linux) Micro() (io.ReadCloser, error) {
	cmd := exec.Command("pw-record", "--raw", "--rate", "24000", "--channels", "1", "--format", "s16", "--latency", "40ms", "-")
	son, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &enregistreur{cmd: cmd, son: son}, nil
}

type enregistreur struct {
	cmd  *exec.Cmd
	son  io.Reader
	fois sync.Once
}

// Read rend io.EOF quand pw-record s'arrête, après tout ce qu'il a écrit.
func (e *enregistreur) Read(p []byte) (int, error) { return e.son.Read(p) }

func (e *enregistreur) Close() error {
	e.fois.Do(func() {
		_ = e.cmd.Process.Signal(syscall.SIGTERM)
		time.AfterFunc(time.Second, func() {
			_ = e.cmd.Process.Kill()
			_ = e.cmd.Wait()
		})
	})
	return nil
}

func (l *linux) Copier(texte string) error {
	cmd := exec.Command("wl-copy", "--type", "text/plain;charset=utf-8")
	cmd.Stdin = strings.NewReader(texte)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("wl-copy : %w", err)
	}
	return nil
}

// terminaux collent avec Ctrl+Maj+V.
var terminaux = []string{"alacritty", "konsole", "kitty", "foot", "wezterm", "ghostty", "yakuake", "xterm", "ptyxis", "gnome-terminal", "terminator", "tilix", "neonmux"}

func estTerminal(classe string) bool {
	classe = strings.ToLower(classe)
	for _, t := range terminaux {
		if strings.Contains(classe, t) {
			return true
		}
	}
	return false
}

func (l *linux) Coller(f fenetre) error {
	const ctrl, maj, v = 29, 42, 47
	if estTerminal(f.classe) {
		return l.taper(ctrl, maj, v)
	}
	return l.taper(ctrl, v)
}
