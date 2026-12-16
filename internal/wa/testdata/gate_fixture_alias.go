package fixture

import (
	"reflect"

	wm "go.mau.fi/whatsmeow"
)

// aliased hides whatsmeow behind an alias and reaches methods by name: the
// gates must still flag it.
func aliased(cli any) {
	wm.NewClient(nil, nil)
	_ = reflect.ValueOf(cli).MethodByName("MarkRead")
	_ = reflect.ValueOf(cli).Method(0)
	cli.DangerousInternals()
}
