//go:build !windows

package desktop

import "errors"

func Run(Backend) error {
	return errors.New("the Remote MCP desktop application requires Windows")
}
