package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ThiraSoft/gladyss/synthese"
)

func dire(t *testing.T, h http.Handler, cible, corps string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, cible, strings.NewReader(corps))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSaySansAutotuneLaisseLEffetEteint(t *testing.T) {
	h, sp, _ := serveurDeTest(t, 10*time.Millisecond)
	if rec := dire(t, h, "/say", `{"text":"bonjour"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("code %d : %s", rec.Code, rec.Body)
	}
	sp.attendDemarrage(t)
	if at := sp.autotunesDemandes()[0]; at == nil || at.Enabled {
		t.Errorf("autotune = %+v, want éteint", at)
	}
}

func TestSayAllumeLAutotuneAvecLesReglagesDemandes(t *testing.T) {
	h, sp, _ := serveurDeTest(t, 10*time.Millisecond)
	rec := dire(t, h, "/say", `{"text":"bonjour","autotune":{"flatten":0.8,"scale":"penta"}}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("code %d : %s", rec.Code, rec.Body)
	}
	sp.attendDemarrage(t)
	at := sp.autotunesDemandes()[0]
	if !at.Enabled || at.Flatten != 0.8 || at.Scale != "penta" || at.Metal != 0.12 || at.Hold != 1.0 {
		t.Errorf("autotune = %+v", at)
	}
}

func TestSayAccepteAutotuneEnParametre(t *testing.T) {
	h, sp, _ := serveurDeTest(t, 10*time.Millisecond)
	if rec := dire(t, h, "/say?autotune=on", `{"text":"bonjour"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("code %d : %s", rec.Code, rec.Body)
	}
	sp.attendDemarrage(t)
	if at := sp.autotunesDemandes()[0]; !at.Enabled || at.Scale != "minor" {
		t.Errorf("autotune = %+v", at)
	}
}

func TestSayRefuseUnAutotuneInvalide(t *testing.T) {
	h, _, _ := serveurDeTest(t, 10*time.Millisecond)
	for _, cas := range []struct{ cible, corps, motif string }{
		{"/say", `{"text":"a","autotune":{"scale":"dorian"}}`, "dorian"},
		{"/say", `{"text":"a","autotune":{"flaten":1}}`, "flaten"},
		{"/say?autotune=peut-etre", `{"text":"a"}`, "on ou off"},
		{"/v1/audio/speech", `{"input":"a","autotune":{"root":"H"}}`, "racine"},
	} {
		rec := dire(t, h, cas.cible, cas.corps)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), cas.motif) {
			t.Errorf("%s %s : %d %s", cas.cible, cas.corps, rec.Code, rec.Body)
		}
	}
}

func TestServiceAvecAutotuneParDefautSeLaisseEteindre(t *testing.T) {
	sp := newFakeSpeaker(10 * time.Millisecond)
	c := synthese.NouveauControleur(sp)
	c.Start()
	t.Cleanup(c.Close)
	on := autotuneOff()
	on.Enabled = true
	h := newServerAutotune(c, nil, "estelle", func() []string { return nil }, 1, 1, on, nil)
	dire(t, h, "/say", `{"text":"un"}`)
	sp.attendDemarrage(t)
	dire(t, h, "/say", `{"text":"deux","autotune":false}`)
	sp.attendDemarrage(t)
	got := sp.autotunesDemandes()
	if !got[0].Enabled || got[1].Enabled {
		t.Errorf("autotunes = %+v, %+v", got[0], got[1])
	}
}
