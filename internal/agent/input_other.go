//go:build !windows

package agent

import (
	"fmt"
	"log"
	"os"
	"strings"
)

// Off Windows there is no desktop to drive. With FLYLAN_FAKE_INPUT=1
// the agent still accepts input and logs it, for end-to-end tests.
var inputSupported = os.Getenv("FLYLAN_FAKE_INPUT") == "1"

func newInjector() injector { return logInput{} }

type logInput struct{}

func (logInput) out(f string, a ...any) error {
	log.Printf("input "+f, a...)
	return nil
}

func (l logInput) moveAbs(x, y float64, virtual bool) error {
	return l.out("move %.3f,%.3f virtual=%v", x, y, virtual)
}
func (l logInput) moveRel(dx, dy int) error      { return l.out("rel %d,%d", dx, dy) }
func (l logInput) button(b int, down bool) error { return l.out("button %d %v", b, down) }
func (l logInput) wheel(dx, dy int) error        { return l.out("wheel %d,%d", dx, dy) }
func (l logInput) key(k keyDef, down bool) error {
	return l.out("key %s %v", fmt.Sprintf("%#x/%v/%#x", k.sc, k.ext, k.vk), down)
}
func (l logInput) keyVK(k keyDef, down bool) error {
	return l.out("keyvk %s %v", fmt.Sprintf("%#x/%v/%#x", k.sc, k.ext, k.vk), down)
}
func (l logInput) combo(keys []keyDef) error {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%#x/%v/%#x", k.sc, k.ext, k.vk)
	}
	return l.out("combo %s", strings.Join(parts, " "))
}
func (l logInput) lock() error { return l.out("lock") }
func (l logInput) sas() error  { return l.out("sas") }
