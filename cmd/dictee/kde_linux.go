package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	nomBus    = "org.gladyss.Dictee"
	composant = "gladyss_dictee"

	// Les touches de Qt : Inser, et Échap. Dicter prend une touche seule : une
	// touche tenue se répète, et dans une combinaison, lâcher Alt avant Espace
	// ferait de Meta+Alt+Espace un Meta+Espace, le raccourci d'un autre.
	toucheDictee = 0x01000006
	toucheEchap  = 0x01000000
)

// kde parle au bureau par D-Bus : les raccourcis globaux, dont l'appui et le
// relâchement, et la fenêtre active.
type kde struct {
	bus     *dbus.Conn
	touches dbus.BusObject
	reponse chan [3]string
	une     sync.Mutex // une question à la fois à KWin
}

type sequence struct{ Touches []int32 }

func action(nom, libelle string) []string {
	return []string{composant, nom, "Dictée", libelle}
}

var (
	actionDicter = action("dicter", "Dicter un texte")
	actionEchap  = action("annuler", "Annuler la dictée")
)

func ouvrirKDE(envoyer func(evenement)) (*kde, error) {
	bus, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, err
	}
	k := &kde{bus: bus, touches: bus.Object("org.kde.kglobalaccel", "/kglobalaccel"), reponse: make(chan [3]string, 8)}
	if err := k.preparer(envoyer); err != nil {
		bus.Close()
		return nil, err
	}
	return k, nil
}

func (k *kde) preparer(envoyer func(evenement)) error {
	r, err := k.bus.RequestName(nomBus, dbus.NameFlagDoNotQueue)
	if err != nil {
		return err
	}
	if r != dbus.RequestNameReplyPrimaryOwner {
		return errors.New("la dictée tourne déjà")
	}
	if err := k.bus.Export(recepteur{k.reponse}, "/dictee", nomBus); err != nil {
		return err
	}
	for _, a := range [][]string{actionDicter, actionEchap} {
		if err := k.accel("doRegister", a); err != nil {
			return fmt.Errorf("raccourcis de KDE : %w", err)
		}
	}
	// 8 pose la touche d'origine, 2 la rend active : si elle a été changée
	// dans la configuration du système, c'est la nouvelle qui revient.
	if err := k.accel("setShortcutKeys", actionDicter, combinaison(toucheDictee), uint32(8)); err != nil {
		return err
	}
	var prises []sequence
	if err := k.touches.Call("org.kde.KGlobalAccel.setShortcutKeys", 0, actionDicter, combinaison(toucheDictee), uint32(2)).Store(&prises); err != nil {
		return err
	}
	if len(prises) == 0 || len(prises[0].Touches) == 0 || prises[0].Touches[0] == 0 {
		log.Print("aucune touche pour dicter : elle est prise, ou retirée. Elle se choisit dans la configuration du système, Raccourcis clavier")
	}
	if err := k.Echap(false); err != nil { // un arrêt brutal a pu la laisser prise
		return err
	}
	var chemin dbus.ObjectPath
	if err := k.touches.Call("org.kde.KGlobalAccel.getComponent", 0, composant).Store(&chemin); err != nil {
		return err
	}
	if err := k.bus.AddMatchSignal(dbus.WithMatchObjectPath(chemin), dbus.WithMatchInterface("org.kde.kglobalaccel.Component")); err != nil {
		return err
	}
	signaux := make(chan *dbus.Signal, 32)
	k.bus.Signal(signaux)
	go func() {
		for s := range signaux {
			if len(s.Body) < 2 || s.Path != chemin {
				continue
			}
			nom, _ := s.Body[1].(string)
			switch s.Name + " " + nom {
			case "org.kde.kglobalaccel.Component.globalShortcutPressed dicter":
				envoyer(evenement{genre: appui})
			case "org.kde.kglobalaccel.Component.globalShortcutReleased dicter":
				envoyer(evenement{genre: relache})
			case "org.kde.kglobalaccel.Component.globalShortcutPressed annuler":
				envoyer(evenement{genre: echap})
			}
		}
	}()
	return nil
}

func combinaison(touche int32) []sequence {
	return []sequence{{[]int32{touche, 0, 0, 0}}}
}

func (k *kde) accel(methode string, args ...any) error {
	return k.touches.Call("org.kde.KGlobalAccel."+methode, 0, args...).Err
}

// Echap ne prend la touche que pendant une dictée : le reste du temps, elle
// est aux autres programmes.
func (k *kde) Echap(prise bool) error {
	if prise {
		return k.accel("setShortcutKeys", actionEchap, combinaison(toucheEchap), uint32(2|4))
	}
	return k.accel("setInactive", actionEchap)
}

// recepteur est appelé par le script donné à KWin.
type recepteur struct{ c chan [3]string }

func (r recepteur) Fenetre(jeton, id, classe string) *dbus.Error {
	select {
	case r.c <- [3]string{jeton, id, classe}:
	default:
	}
	return nil
}

// Fenetre demande à KWin la fenêtre active. Sous Wayland, seul un script
// chargé dans KWin peut la connaître.
func (k *kde) Fenetre() (fenetre, error) {
	k.une.Lock()
	defer k.une.Unlock()
	jeton := composant + strconv.FormatInt(time.Now().UnixNano(), 36)
	fichier := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), jeton+".js")
	script := fmt.Sprintf(`var f = workspace.activeWindow;
callDBus(%q, "/dictee", %q, "Fenetre", %q, f ? String(f.internalId) : "", f ? String(f.resourceClass) : "");
`, nomBus, nomBus, jeton)
	if err := os.WriteFile(fichier, []byte(script), 0o600); err != nil {
		return fenetre{}, err
	}
	defer os.Remove(fichier)
	scripts := k.bus.Object("org.kde.KWin", "/Scripting")
	var id int32
	if err := scripts.Call("org.kde.kwin.Scripting.loadScript", 0, fichier, jeton).Store(&id); err != nil {
		return fenetre{}, err
	}
	defer scripts.Call("org.kde.kwin.Scripting.unloadScript", 0, jeton)
	chemin := dbus.ObjectPath(fmt.Sprintf("/Scripting/Script%d", id))
	if err := k.bus.Object("org.kde.KWin", chemin).Call("org.kde.kwin.Script.run", 0).Err; err != nil {
		return fenetre{}, err
	}
	delai := time.After(time.Second)
	for {
		select {
		case r := <-k.reponse:
			if r[0] == jeton {
				return fenetre{r[1], r[2]}, nil
			}
		case <-delai:
			return fenetre{}, errors.New("KWin n'a pas dit quelle fenêtre est active")
		}
	}
}

func (k *kde) Close() {
	_ = k.Echap(false)
	_ = k.accel("setInactive", actionDicter)
	k.bus.Close()
}
