//go:build !windows

package main

import (
	"errors"
	"net"
	"os"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

var errSSHAgentNotConfigured = errors.New("SSH_AUTH_SOCK is not set")

func dialSSHAgentSigners() ([]ssh.Signer, func(), error) {
	noop := func() {}
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, noop, errSSHAgentNotConfigured
	}
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return nil, noop, err
	}
	signers, err := agent.NewClient(conn).Signers()
	if err != nil {
		_ = conn.Close()
		return nil, noop, err
	}
	if len(signers) == 0 {
		_ = conn.Close()
		return nil, noop, nil
	}
	return signers, func() { _ = conn.Close() }, nil
}
