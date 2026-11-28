//go:build !unix

package cli

import (
	"context"
	"fmt"
	"io"
)

func serve(_ context.Context, _, _, _ string, stderr io.Writer) int {
	fmt.Fprintln(stderr, "zdx-go coordinator: serve needs Unix")
	return 1
}
