//go:build windows

package performance

import (
	"fmt"
	"runtime"

	"golang.org/x/sys/windows"
)

func collectHostOS() string {
	v := windows.RtlGetVersion()
	if v != nil && v.MajorVersion > 0 {
		return fmt.Sprintf("Windows %d.%d.%d (%s)", v.MajorVersion, v.MinorVersion, v.BuildNumber, runtime.GOARCH)
	}
	return fmt.Sprintf("Windows (%s)", runtime.GOARCH)
}
