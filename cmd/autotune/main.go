// Commande autotune : passe un WAV mono par l'autotune de gladyss, par blocs
// comme en direct. Sert à l'écoute et à la comparaison avec
// scripts/autotune.py de legumemusic sur la même entrée.
//
//	go run ./cmd/autotune [-flatten 0.5 -scale minor -root median -metal 0.12 -glide 0 -hold 1] in.wav out.wav
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/ThiraSoft/gladyss/audio/autotune"
	"github.com/ThiraSoft/golem/audio/wav"
)

func main() {
	p := autotune.Nova()
	flag.Float64Var(&p.Flatten, "flatten", p.Flatten, "0 keeps the intonation, 1 makes it a single note")
	flag.StringVar(&p.Scale, "scale", p.Scale, "chromatic, minor or penta")
	flag.StringVar(&p.Root, "root", p.Root, "median, median-2, or a note name such as A")
	flag.Float64Var(&p.Metal, "metal", p.Metal, "comb echo gain, 0 for none")
	flag.Float64Var(&p.Glide, "glide", p.Glide, "seconds to slide from one note to the next")
	flag.Float64Var(&p.Hold, "hold", p.Hold, "semitones the voice must leave its note by to change note")
	block := flag.Int("block", 1920, "samples per block, 80 ms at 24 kHz like Pocket TTS")
	flag.Parse()
	if flag.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "usage: autotune [flags] in.wav out.wav")
		os.Exit(2)
	}
	if err := run(p, *block, flag.Arg(0), flag.Arg(1)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(p autotune.Params, block int, in, out string) error {
	f, err := os.Open(in)
	if err != nil {
		return err
	}
	x, rate, err := wav.Read(f)
	f.Close()
	if err != nil {
		return err
	}
	t, err := autotune.New(rate, p)
	if err != nil {
		return err
	}
	y := make([]float32, 0, len(x))
	for i := 0; i < len(x); i += block {
		y = append(y, t.Process(x[i:min(i+block, len(x))])...)
	}
	y = append(y, t.Flush()...)
	g, err := os.Create(out)
	if err != nil {
		return err
	}
	if err := wav.Write(g, y, rate); err != nil {
		g.Close()
		return err
	}
	c, root, _ := t.Centre()
	fmt.Printf("%s : %.2f s, latence %v, centre %.2f, racine %d\n", out, float64(len(y))/float64(rate), t.Latency(), c, root)
	return g.Close()
}
