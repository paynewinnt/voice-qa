//go:build !windows

package performance

import (
	"fmt"
	"os"
	"runtime"
	"strings"
)

func collectHostOS() string {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile("/etc/os-release"); err == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "PRETTY_NAME=") {
					name := strings.Trim(strings.TrimPrefix(line, "PRETTY_NAME="), "\"' \r\n")
					if name != "" {
						return fmt.Sprintf("%s (%s/%s)", name, runtime.GOOS, runtime.GOARCH)
					}
				}
			}
		}
	}
	return fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)
}
