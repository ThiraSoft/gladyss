package main

import (
	"os"
	"runtime"
	"strconv"
)

// La synthèse est en Go pur et prend tous les cœurs qu'on lui laisse, alors
// qu'elle plafonne sur la mémoire bien avant : sur un i7-9700K (8 cœurs), elle
// va 2,4 fois plus vite que la parole sur 8 cœurs, 2,0 fois sur 4, 1,8 fois sur
// 3. Par défaut gladyss n'en prend donc que la moitié, et passe derrière le
// reste de la machine. Cf. README, « Charge du processeur ».

// defaultNice est la priorité que gladyss se donne au démarrage.
const defaultNice = 10

// coeursParDefaut rend le nombre de cœurs à laisser à la synthèse quand
// GOMAXPROCS n'est pas défini : la moitié, au moins deux, au plus tous.
func coeursParDefaut(total int) int {
	return min(max(total/2, 2), max(total, 1))
}

// niceVoulu lit GLADYSS_NICE : vide, la valeur par défaut ; 0, ne rien changer.
func niceVoulu(v string) int {
	if v == "" {
		return defaultNice
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return defaultNice
	}
	return min(n, 19)
}

// reglerProcesseur applique les deux réglages. Un GOMAXPROCS donné dans
// l'environnement est respecté tel quel.
func reglerProcesseur() (coeurs, nice int) {
	if os.Getenv("GOMAXPROCS") == "" {
		runtime.GOMAXPROCS(coeursParDefaut(runtime.NumCPU()))
	}
	nice = niceVoulu(os.Getenv("GLADYSS_NICE"))
	if nice > 0 {
		baisserPriorite(nice)
	}
	return runtime.GOMAXPROCS(0), nice
}
