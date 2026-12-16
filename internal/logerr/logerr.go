// Package logerr names errors for logs without their text: the text of an
// error from whatsmeow can carry JIDs and phone numbers, which are never
// logged.
package logerr

import (
	"errors"
	"fmt"
)

// Type names the innermost error's type (following Unwrap), "<nil>" for nil.
func Type(err error) string {
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return fmt.Sprintf("%T", err)
		}

		err = inner
	}
}
