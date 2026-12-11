package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"strings"

	"github.com/ThiraSoft/golem/stt"
)

// TranscripteurFlux transcrit un audio reçu au fil de l'eau.
type TranscripteurFlux interface {
	// TranscribeStream lit du PCM s16le mono à 24 kHz jusqu'à la fin de pcm.
	// segment reçoit chaque segment, possiblement depuis une autre goroutine,
	// et n'est plus appelé après le retour de la méthode.
	TranscribeStream(ctx context.Context, pcm io.Reader, segment func(string)) (string, error)
}

// TranscribeStream charge le modèle si besoin puis transcrit pcm au fil de
// l'eau. Il suit le même cycle de vie que Transcribe.
func (t *TranscripteurDiffere) TranscribeStream(ctx context.Context, pcm io.Reader, segment func(string)) (string, error) {
	m, err := t.prendre()
	if err != nil {
		return "", err
	}
	defer t.rendre()
	return transcrireFluxSansPanique(ctx, m, pcm, segment)
}

// transcrireFluxSansPanique rend en erreur une panique du modèle, comme
// transcrireSansPanique.
func transcrireFluxSansPanique(ctx context.Context, m modele, pcm io.Reader, segment func(string)) (texte string, err error) {
	defer func() {
		if r := recover(); r != nil {
			texte, err = "", fmt.Errorf("unreadable audio: %v", r)
		}
	}()
	return m.Stream(ctx, pcm, segment)
}

// pcmVersFloat convertit des échantillons s16le en flottants dans [-1, 1).
// Un octet final isolé est ignoré.
func pcmVersFloat(b []byte) []float32 {
	out := make([]float32, len(b)/2)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(b[2*i:]))) / 32768
	}
	return out
}

// Stream transcrit pcm (s16le mono à 24 kHz) au fil de la lecture. Le texte
// rendu est la somme des segments, sans espaces au bord.
func (b modeleSTT) Stream(ctx context.Context, pcm io.Reader, segment func(string)) (string, error) {
	live := b.m.Stream(ctx)
	var sb strings.Builder
	fini := make(chan struct{})
	go func() {
		defer close(fini)
		for seg := range live.Text() {
			segment(seg.Text)
			sb.WriteString(seg.Text)
		}
	}()
	// Toute sortie, panique comprise, ferme le flux et attend la goroutine
	// des segments : Close ne fait rien la seconde fois.
	defer func() {
		_ = live.Close()
		<-fini
	}()

	// Une lecture de pcm peut couper un échantillon en deux : l'octet isolé
	// attend la lecture suivante.
	const tailleLecture = 2 * stt.SampleRate
	limite := int(dureeMax.Seconds()) * stt.SampleRate
	buf := make([]byte, tailleLecture)
	var reste []byte
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, errLecture := pcm.Read(buf)
		if n > 0 {
			data := append(reste, buf[:n]...)
			entier := len(data) - len(data)%2
			reste = append([]byte(nil), data[entier:]...)
			samples := pcmVersFloat(data[:entier])
			total += len(samples)
			if total > limite {
				return "", fmt.Errorf("audio longer than %s", dureeMax)
			}
			live.Write(samples)
		}
		if errLecture == io.EOF {
			break
		}
		if errLecture != nil {
			return "", errLecture
		}
	}

	// Le silence final laisse golem vider le dernier mot.
	live.Write(make([]float32, int(silenceFinal.Seconds()*stt.SampleRate)))
	if err := live.Close(); err != nil {
		return "", err
	}
	<-fini
	if err := live.Err(); err != nil {
		return "", err
	}
	return strings.TrimSpace(sb.String()), nil
}
