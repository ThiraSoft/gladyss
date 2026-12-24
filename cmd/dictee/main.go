// Dictee est la bulle de dictée du bureau : un raccourci clavier l'ouvre, le
// texte s'y écrit pendant qu'on parle, puis il est collé dans le champ qui
// avait le focus. La transcription et la traduction sont faites par gladyss.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func main() {
	log.SetFlags(0)
	adresse := flag.String("gladyss", "127.0.0.1:8420", "adresse de gladyss")
	modele := flag.String("modele", "voxtral-cpu", "modèle de transcription : voxtral-cpu, voxtral ou kyutai")
	traducteur := flag.String("traducteur", "gemma-cpu", "modèle de traduction : gemma-cpu ou gemma")
	flag.Parse()

	dossier, err := os.UserConfigDir()
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s, err := ouvrirSysteme()
	if err != nil {
		log.Fatal(err)
	}
	defer s.Fermer()
	a := nouvelleAppli(s, &gladyss{adresse: *adresse, modele: *modele, traducteur: *traducteur}, filepath.Join(dossier, "gladyss", "dictee.json"))
	if err := a.tourner(ctx); err != nil && !errors.Is(err, context.Canceled) {
		s.Fermer()
		log.Fatal(err)
	}
}
