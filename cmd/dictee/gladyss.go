package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"syscall"
)

// gladyss est le client du service.
type gladyss struct{ adresse, modele, traducteur string }

// ligne est une ligne de la transcription en direct.
type ligne struct {
	Text        string
	Silence     float64 // secondes de son écoutées depuis le dernier mot
	Final       *string
	Translation *string
	Error       string
}

// transcrire envoie pcm au fil de l'eau et donne chaque ligne à recevoir.
// vers, s'il n'est pas vide, demande aussi la traduction.
func (g *gladyss) transcrire(ctx context.Context, pcm io.Reader, vers string, recevoir func(ligne)) error {
	q := url.Values{"model": {g.modele}}
	if vers != "" {
		q.Set("translate", vers)
		q.Set("translator", g.traducteur)
	}
	rep, err := g.poster(ctx, "/v1/audio/transcriptions/stream?"+q.Encode(), "application/octet-stream", pcm)
	if err != nil {
		return err
	}
	defer rep.Body.Close()
	lignes := bufio.NewScanner(rep.Body)
	lignes.Buffer(nil, 1<<20)
	for lignes.Scan() {
		var l ligne
		if err := json.Unmarshal(lignes.Bytes(), &l); err != nil {
			return err
		}
		recevoir(l)
	}
	return lignes.Err()
}

func (g *gladyss) traduire(ctx context.Context, texte, vers string) (string, error) {
	corps, _ := json.Marshal(map[string]string{"text": texte, "to": vers, "translator": g.traducteur})
	rep, err := g.poster(ctx, "/v1/translations", "application/json", bytes.NewReader(corps))
	if err != nil {
		return "", err
	}
	defer rep.Body.Close()
	var r struct{ Text string }
	err = json.NewDecoder(rep.Body).Decode(&r)
	return r.Text, err
}

func (g *gladyss) poster(ctx context.Context, chemin, genre string, corps io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+g.adresse+chemin, corps)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", genre)
	rep, err := http.DefaultClient.Do(req)
	if errors.Is(err, syscall.ECONNREFUSED) {
		return nil, errors.New("gladyss ne répond pas")
	}
	if err != nil {
		return nil, err
	}
	if rep.StatusCode != http.StatusOK {
		defer rep.Body.Close()
		if rep.StatusCode == http.StatusConflict {
			return nil, errors.New("une autre dictée est déjà en cours")
		}
		var e struct{ Error string }
		_ = json.NewDecoder(io.LimitReader(rep.Body, 1<<16)).Decode(&e)
		return nil, fmt.Errorf("gladyss : %s %s", rep.Status, e.Error)
	}
	return rep, nil
}

// tampon garde le son que gladyss ne lit pas encore : au premier appel, il
// charge ses modèles pendant qu'on parle déjà.
type tampon struct {
	mu   sync.Mutex
	plus *sync.Cond
	b    []byte
	fini bool
}

func nouveauTampon() *tampon {
	t := &tampon{}
	t.plus = sync.NewCond(&t.mu)
	return t
}

func (t *tampon) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fini {
		return 0, io.ErrClosedPipe
	}
	t.b = append(t.b, p...)
	t.plus.Broadcast()
	return len(p), nil
}

func (t *tampon) Read(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for len(t.b) == 0 {
		if t.fini {
			return 0, io.EOF
		}
		t.plus.Wait()
	}
	n := copy(p, t.b)
	t.b = t.b[n:]
	return n, nil
}

// Close finit le son : ce qui reste est encore lu.
func (t *tampon) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.fini = true
	t.plus.Broadcast()
	return nil
}
