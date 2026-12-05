//go:build !windows

// Package winsvc runs the agent as a Windows service; elsewhere it does nothing.
package winsvc

import "errors"

const Name = "FlyLanAgent"

func IsService() bool                         { return false }
func Run(logf func(string, ...any)) error     { return errors.New("windows only") }
func Install(startArgs []string) error        { return errors.New("windows only") }
func Uninstall() error                        { return errors.New("windows only") }
func TakeOver(logf func(string, ...any)) bool { return false }
