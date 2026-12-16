package logerr

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestType_InnermostTypeOnly(t *testing.T) {
	t.Parallel()

	inner := &os.PathError{Op: "open", Path: "+15555550199", Err: errors.New("secret 15555550199@s.whatsapp.net")}
	wrapped := fmt.Errorf("wa: logout: %w", fmt.Errorf("send: %w", inner))

	got := Type(wrapped)
	if got != "*errors.errorString" {
		t.Errorf("Type = %q, want the innermost type", got)
	}

	if strings.Contains(got, "1555") {
		t.Errorf("Type carries the error text: %q", got)
	}

	if Type(nil) != "<nil>" {
		t.Errorf("Type(nil) = %q", Type(nil))
	}
}
