//go:build windows

package interrupt

import "os"

func killSelf() { os.Exit(137) }
