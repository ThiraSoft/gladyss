package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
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

func (m fauxModele) Stream(_ context.Context, pcm io.Reader, segment func(string)) (string, error) {
	m.enCours.Add(1)
	defer m.enCours.Add(-1)
	if _, err := io.Copy(io.Discard, pcm); err != nil {
		return "", err
	}
	time.Sleep(m.duree)
	segment(" un")
	segment(" deux")
	return "un deux", nil
}

func (modelePaniquant) Stream(context.Context, io.Reader, func(string)) (string, error) {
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
	texte, err := tr.TranscribeStream(context.Background(), strings.NewReader("xxxx"), func(s string) { segs = append(segs, s) })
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
	_, err := tr.TranscribeStream(context.Background(), strings.NewReader("xx"), func(string) {})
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
	if _, err := tr.TranscribeStream(context.Background(), strings.NewReader("xx"), func(string) {}); err == nil {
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
	texte, err := tr.TranscribeStream(context.Background(), pr, func(string) { mu.Lock(); n++; mu.Unlock() })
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
