package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fauxFlux rend un segment par lecture de pcm (le texte lu, précédé d'une
// espace) ; err remplace le texte final.
type fauxFlux struct {
	err     error
	annules atomic.Int32 // flux dont le contexte a été annulé
}

func (f *fauxFlux) TranscribeStream(ctx context.Context, pcm io.Reader, segment func(string, float64)) (string, error) {
	buf := make([]byte, 4096)
	var tout []string
	for {
		n, err := pcm.Read(buf)
		if n > 0 {
			tout = append(tout, string(buf[:n]))
			segment(" "+string(buf[:n]), 0)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				f.annules.Add(1)
			}
			return "", err
		}
	}
	if f.err != nil {
		return "", f.err
	}
	return strings.Join(tout, " "), nil
}

func (f *fauxFlux) Transcribe(context.Context, []byte) (string, error) { return "", nil }

// ligne lit la ligne NDJSON suivante.
func ligne(t *testing.T, r *bufio.Reader) map[string]string {
	t.Helper()
	b, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("lecture: %v (lu %q)", err, b)
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("ligne %q: %v", b, err)
	}
	return m
}

// ouvrirFlux poste un corps alimenté par le pipe rendu, sur srv.
func ouvrirFlux(t *testing.T, ctx context.Context, url string) (*io.PipeWriter, *http.Response) {
	t.Helper()
	pr, pw := io.Pipe()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, pr)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return pw, resp
}

func TestFluxSegmentsAvantLaFin(t *testing.T) {
	srv := httptest.NewServer(transcriptionsFlux(&fauxFlux{}, nil))
	defer srv.Close()
	pw, resp := ouvrirFlux(t, context.Background(), srv.URL+"?rate=24000")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-ndjson") {
		t.Fatalf("code %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	r := bufio.NewReader(resp.Body)
	pw.Write([]byte("un"))
	// Le segment arrive avant que le corps ne soit fini : full duplex.
	if m := ligne(t, r); m["text"] != " un" {
		t.Fatalf("ligne %v", m)
	}
	pw.Write([]byte("deux"))
	if m := ligne(t, r); m["text"] != " deux" {
		t.Fatalf("ligne %v", m)
	}
	pw.Close()
	if m := ligne(t, r); m["final"] != "un deux" {
		t.Fatalf("ligne %v", m)
	}
}

func TestFluxOccupe(t *testing.T) {
	defer func(d time.Duration) { attenteFlux = d }(attenteFlux)
	attenteFlux = 50 * time.Millisecond
	srv := httptest.NewServer(transcriptionsFlux(&fauxFlux{}, nil))
	defer srv.Close()
	pw, resp := ouvrirFlux(t, context.Background(), srv.URL)
	defer resp.Body.Close()
	defer pw.Close()

	second, err := http.Post(srv.URL, "application/octet-stream", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	second.Body.Close()
	if second.StatusCode != http.StatusConflict {
		t.Fatalf("second flux: code %d, want 409", second.StatusCode)
	}

	// Le premier fini, un autre passe.
	pw.Close()
	io.Copy(io.Discard, resp.Body)
	troisieme, err := http.Post(srv.URL, "application/octet-stream", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	troisieme.Body.Close()
	if troisieme.StatusCode != http.StatusOK {
		t.Fatalf("après la fin du premier: code %d, want 200", troisieme.StatusCode)
	}
}

func TestFluxFrequence(t *testing.T) {
	srv := httptest.NewServer(transcriptionsFlux(&fauxFlux{}, nil))
	defer srv.Close()
	for url, code := range map[string]int{
		"?rate=16000": http.StatusBadRequest,
		"?rate=abc":   http.StatusBadRequest,
		"?rate=24000": http.StatusOK,
		"":            http.StatusOK,
	} {
		resp, err := http.Post(srv.URL+url, "application/octet-stream", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != code {
			t.Errorf("%q: code %d, want %d", url, resp.StatusCode, code)
		}
	}
}

func TestFluxSansModele(t *testing.T) {
	rec := httptest.NewRecorder()
	transcriptionsFlux(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x")))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("sans modèle: code %d, want 503", rec.Code)
	}
	rec = httptest.NewRecorder()
	transcriptionsFlux(&fauxFlux{}, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: code %d, want 405", rec.Code)
	}
}

// Le téléphone qui coupe arrête la transcription aussitôt, et ne laisse pas
// la route occupée.
func TestFluxClientCoupe(t *testing.T) {
	f := &fauxFlux{}
	srv := httptest.NewServer(transcriptionsFlux(f, nil))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	pw, resp := ouvrirFlux(t, ctx, srv.URL)
	defer pw.Close()
	r := bufio.NewReader(resp.Body)
	pw.Write([]byte("un"))
	ligne(t, r)
	cancel()
	resp.Body.Close()

	limite := time.Now().Add(time.Second)
	for f.annules.Load() == 0 && time.Now().Before(limite) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.annules.Load() == 0 {
		t.Fatal("la transcription a continué après la coupure")
	}
	var code int
	for time.Now().Before(limite.Add(time.Second)) {
		resp, err := http.Post(srv.URL, "application/octet-stream", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if code = resp.StatusCode; code == http.StatusOK {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("après coupure: code %d, want 200", code)
}

func TestFluxErreur(t *testing.T) {
	srv := httptest.NewServer(transcriptionsFlux(&fauxFlux{err: errors.New("modèle en panne")}, nil))
	defer srv.Close()
	resp, err := http.Post(srv.URL, "application/octet-stream", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	r := bufio.NewReader(resp.Body)
	ligne(t, r) // le segment
	m := ligne(t, r)
	if m["error"] != "modèle en panne" || m["final"] != "" {
		t.Fatalf("dernière ligne %v", m)
	}
}

func TestFluxMonteDansLeServeur(t *testing.T) {
	srv := httptest.NewServer(newServer(nil, nil, "estelle", func() []string { return nil }, 1.0, 1.0, &fauxFlux{}))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/audio/transcriptions/stream", "application/octet-stream", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("code %d", resp.StatusCode)
	}
	// Sans transcription configurée : 503, pas 404.
	srv2 := httptest.NewServer(newServer(nil, nil, "estelle", func() []string { return nil }, 1.0, 1.0, nil))
	defer srv2.Close()
	resp2, err := http.Post(srv2.URL+"/v1/audio/transcriptions/stream", "application/octet-stream", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("sans stt: code %d", resp2.StatusCode)
	}
}

// Annuler puis reparler aussitôt : le second flux attend que le premier ait
// fini de se fermer, au lieu d'un 409.
func TestFluxAttendLaPlace(t *testing.T) {
	srv := httptest.NewServer(transcriptionsFlux(&fauxFlux{}, nil))
	defer srv.Close()
	pw, resp := ouvrirFlux(t, context.Background(), srv.URL)
	defer resp.Body.Close()

	code := make(chan int, 1)
	go func() {
		r, err := http.Post(srv.URL, "application/octet-stream", strings.NewReader("x"))
		if err != nil {
			code <- 0
			return
		}
		r.Body.Close()
		code <- r.StatusCode
	}()
	time.Sleep(300 * time.Millisecond)
	pw.Close()
	io.Copy(io.Discard, resp.Body)
	if c := <-code; c != http.StatusOK {
		t.Fatalf("second flux: code %d, want 200", c)
	}
}
