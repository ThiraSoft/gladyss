//go:build !linux

package main

import (
	"errors"
	"runtime"
)

func ouvrirSysteme() (systeme, error) {
	return nil, errors.New("dictee: pas encore de version pour " + runtime.GOOS)
}
