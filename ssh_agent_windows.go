//go:build windows

package main

import (
	"errors"

	"golang.org/x/crypto/ssh"
)

var errSSHAgentNotConfigured = errors.New("ssh-agent is not supported on Windows")

func dialSSHAgentSigners() ([]ssh.Signer, func(), error) {
	return nil, func() {}, errSSHAgentNotConfigured
}
