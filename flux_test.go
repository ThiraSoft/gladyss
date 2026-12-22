package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ThiraSoft/golem/audio/decode"
	"github.com/ThiraSoft/golem/audio/resample"
	"github.com/ThiraSoft/golem/stt"
)

func (m fauxModele) Stream(_ context.Context, pcm io.Reader, segment func(string, float64)) (string, error) {
	m.enCours.Add(1)
	defer m.enCours.Add(-1)
	if _, err := io.Copy(io.Discard, pcm); err != nil {
		return "", err
	}
	time.Sleep(m.duree)
	segment(" un", 0)
	segment(" deux", 0)
	return "un deux", nil
}

func (modelePaniquant) Stream(context.Context, io.Reader, func(string, float64)) (string, error) {
	panic("index out of range [38] with length 38")
}

func TestPCMVersFloat(t *testing.T) {
	got := pcmVersFloat([]byte{0x00, 0x80, 0xff, 0x7f})
	want := []float32{-1, 32767.0 / 32768}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("pcmVersFloat = %v, want %v", got, want)
	}
}

func TestTranscripteurFluxChargeEtDecharge(t *testing.T) {
	var c compteurs
	tr := nouveauTranscripteur(fabrique(&c, 0), 20*time.Millisecond)
	defer tr.Close()

	var segs []string
	texte, err := tr.TranscribeStream(context.Background(), strings.NewReader("xxxx"), func(s string, _ float64) { segs = append(segs, s) })
	if err != nil || texte != "un deux" {
		t.Fatalf("texte %q, err %v", texte, err)
	}
	if strings.Join(segs, "|") != " un| deux" {
		t.Fatalf("segments %q", segs)
	}
	if n := c.ouverts.Load(); n != 1 {
		t.Fatalf("modèle ouvert %d fois, want 1", n)
	}
	time.Sleep(100 * time.Millisecond)
	if n := c.fermes.Load(); n != 1 {
		t.Fatalf("modèle fermé %d fois après inactivité, want 1", n)
	}
}

func TestTranscripteurFluxPanique(t *testing.T) {
	var fermes atomic.Int32
	tr := nouveauTranscripteur(func() (modele, error) { return modelePaniquant{&fermes}, nil }, 20*time.Millisecond)
	defer tr.Close()
	_, err := tr.TranscribeStream(context.Background(), strings.NewReader("xx"), func(string, float64) {})
	if err == nil || !strings.Contains(err.Error(), "unreadable audio") {
		t.Fatalf("err %v, want unreadable audio", err)
	}
	time.Sleep(100 * time.Millisecond)
	if fermes.Load() != 1 {
		t.Fatal("modèle jamais déchargé après une panique")
	}
}

func TestTranscripteurFluxApresClose(t *testing.T) {
	var c compteurs
	tr := nouveauTranscripteur(fabrique(&c, 0), time.Hour)
	tr.Close()
	if _, err := tr.TranscribeStream(context.Background(), strings.NewReader("xx"), func(string, float64) {}); err == nil {
		t.Fatal("TranscribeStream après Close a réussi")
	}
	if c.ouverts.Load() != 0 {
		t.Fatal("modèle rouvert après Close")
	}
}

// Avec le vrai modèle : le PCM arrive en morceaux d'un nombre impair
// d'octets, comme un corps HTTP peut les couper.
func TestTranscripteurFluxVraiModele(t *testing.T) {
	dir := os.Getenv("GLADYSS_STT")
	if dir == "" {
		t.Skip("GLADYSS_STT non défini : pas de modèle de transcription")
	}
	audio, err := os.ReadFile("testdata/fin-abrupte.wav")
	if err != nil {
		t.Fatal(err)
	}
	samples, rate, channels, err := decode.Decode(bytes.NewReader(audio))
	if err != nil {
		t.Fatal(err)
	}
	mono := resample.To(resample.Mono(samples, channels), rate, stt.SampleRate)
	pcm := make([]byte, 2*len(mono))
	for i, v := range mono {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(max(-1, min(1, v))*32767)))
	}

	pr, pw := io.Pipe()
	go func() {
		for debut := 0; debut < len(pcm); debut += 7001 {
			pw.Write(pcm[debut:min(debut+7001, len(pcm))])
		}
		pw.Close()
	}()

	tr := NouveauTranscripteurDiffere(dir, 0)
	defer tr.Close()
	var mu sync.Mutex
	n := 0
	texte, err := tr.TranscribeStream(context.Background(), pr, func(string, float64) { mu.Lock(); n++; mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(strings.TrimRight(texte, ". "), "nouvelle version") {
		t.Fatalf("fin perdue : %q", texte)
	}
	if n < 2 {
		t.Fatalf("%d segments, want au moins 2", n)
	}
}

// Le silence se compte dans le son écouté : un modèle arrêté n'en annonce pas,
// quel que soit le temps qui passe.
func TestSuivreAnnonceLeSilenceEcoute(t *testing.T) {
	type seg struct {
		texte string
		ou    int
	}
	textes := make(chan seg, 8)
	var position atomic.Int64
	annonces := make(chan float64, 64)
	fini := make(chan string)
	go func() {
		fini <- suivre(textes, func(s seg) (string, int) { return s.texte, s.ou }, func() int { return int(position.Load()) },
			func(s string, silence float64) {
				if s == "" {
					annonces <- silence
				}
			})
	}()
	rien := func(quand string) {
		t.Helper()
		select {
		case s := <-annonces:
			t.Fatalf("%s : silence %v", quand, s)
		case <-time.After(3 * periodeSilence):
		}
	}
	attendu := func(s float64) {
		t.Helper()
		select {
		case got := <-annonces:
			if math.Abs(got-s) > 1e-9 {
				t.Fatalf("silence %v, attendu %v", got, s)
			}
		case <-time.After(time.Second):
			t.Fatalf("pas de silence, attendu %v", s)
		}
	}
	position.Store(100)
	rien("avant le premier mot")
	textes <- seg{" un", 100}
	rien("modèle arrêté sur le mot")
	position.Store(125)
	attendu(2)
	rien("modèle arrêté dans le silence")
	textes <- seg{" deux", 130}
	position.Store(140)
	attendu(0.8)
	close(textes)
	if texte := <-fini; texte != " un deux" {
		t.Fatalf("texte %q", texte)
	}
}
