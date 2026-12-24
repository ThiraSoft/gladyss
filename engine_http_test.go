package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ThiraSoft/gladyss/synthese"
)

func serveurQwen(t *testing.T, prepare func(synthese.Enonce) error) (http.Handler, *fakeSpeaker) {
	t.Helper()
	sp := newFakeSpeaker(10 * time.Millisecond)
	c := synthese.NouveauControleur(sp)
	c.Start()
	t.Cleanup(c.Close)
	h := newServerWith(c, nil, "estelle", func() []string { return []string{"estelle"} }, 1, 1, serverOptions{
		autotune:      autotuneOff(),
		defaultEngine: synthese.MoteurPocket,
		qwenVoices:    func() []string { return []string{"nova"} },
		qwenVoice:     "nova",
		prepare:       prepare,
	}, nil)
	return h, sp
}

func TestSayQwenPrendSaVoixParDefaut(t *testing.T) {
	var prepared []synthese.Enonce
	h, sp := serveurQwen(t, func(e synthese.Enonce) error { prepared = append(prepared, e); return nil })
	rec := dire(t, h, "/say", `{"text":"bonjour","engine":"qwen"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code %d : %s", rec.Code, rec.Body)
	}
	sp.attendDemarrage(t)
	if v := sp.voixDemandees()[0]; v != "nova" {
		t.Errorf("voix %q, want nova", v)
	}
	if len(prepared) != 1 || prepared[0].Engine != "qwen" {
		t.Errorf("préparés : %+v", prepared)
	}
}

func TestSayQwenRefuseUneVoixPocket(t *testing.T) {
	h, _ := serveurQwen(t, nil)
	rec := dire(t, h, "/say?engine=qwen", `{"text":"bonjour","voice":"estelle"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "qwen voice") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestSayRefuseUnMoteurInconnu(t *testing.T) {
	h, _ := serveurQwen(t, nil)
	rec := dire(t, h, "/say", `{"text":"bonjour","engine":"kokoro"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown engine") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

// Une carte pleine se dit à la requête, en 503, et rien n'est mis en file.
func TestSayQwenSansPlaceSurLaCarte(t *testing.T) {
	h, sp := serveurQwen(t, func(synthese.Enonce) error { return errors.New("vk: out of device memory") })
	rec := dire(t, h, "/say", `{"text":"bonjour","engine":"qwen"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "out of device memory") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	time.Sleep(30 * time.Millisecond)
	if n := len(sp.prononces()); n != 0 {
		t.Errorf("%d énoncés prononcés", n)
	}
}

func TestSayQwenNonConfigure(t *testing.T) {
	h, _, _ := serveurDeTest(t, 10*time.Millisecond)
	rec := dire(t, h, "/say", `{"text":"bonjour","engine":"qwen"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "not configured") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestSayQwenVoixInutilisableEst400(t *testing.T) {
	h, _ := serveurQwen(t, func(synthese.Enonce) error {
		return &synthese.ErreurVoix{}
	})
	rec := dire(t, h, "/say", `{"text":"bonjour","engine":"qwen"}`)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestLibererQwen(t *testing.T) {
	libre := true
	c := synthese.NouveauControleur(newFakeSpeaker(time.Millisecond))
	h := newServerWith(c, nil, "estelle", nil, 1, 1, serverOptions{decharger: map[string]func() bool{"qwen": func() bool { return libre }}}, nil)
	for _, attendu := range []int{http.StatusOK, http.StatusConflict} {
		if rec := dire(t, h, "/engines/qwen/unload", ""); rec.Code != attendu {
			t.Errorf("code %d, attendu %d", rec.Code, attendu)
		}
		libre = false
	}
}
