package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	maxScannedBytes = 1 << 20
	maxOutputBytes  = 30_000
)

var (
	errHostKey = errors.New("SSH host key is not trusted")
	errBudget  = errors.New("file scan exceeded the 1 MiB byte budget")
)

func readRemoteFile(parent context.Context, n node, filename string, offset, limit int, timeout time.Duration) (string, error) {
	if filename == "" {
		return "", errors.New("file path is required")
	}
	if err := checkRemotePath(filename); err != nil {
		return "", err
	}
	if err := checkRemotePath(n.DefaultCWD); err != nil {
		return "", errors.New("invalid default_cwd")
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	privateKey, err := os.ReadFile(n.Key)
	if err != nil {
		return "", errors.New("cannot read configured SSH private key")
	}
	signer, err := ssh.ParsePrivateKey(privateKey)
	if err != nil {
		return "", errors.New("invalid SSH private key or key requires a passphrase")
	}
	verify, err := knownhosts.New(n.KnownHosts)
	if err != nil {
		return "", errors.New("cannot load configured known_hosts")
	}
	sshConfig := &ssh.ClientConfig{
		User: n.User,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := verify(hostname, remote, key); err != nil {
				return errHostKey
			}
			return nil
		},
	}

	address := net.JoinHostPort(n.Address, strconv.Itoa(int(n.Port)))
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return "", remoteError(ctx, err, "cannot connect to the configured SSH endpoint")
	}
	defer conn.Close()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return "", remoteError(ctx, err, "cannot set SSH connection deadline")
	}

	transport, channels, requests, err := ssh.NewClientConn(conn, address, sshConfig)
	if err != nil {
		return "", remoteError(ctx, err, "SSH handshake or authentication failed")
	}
	client := ssh.NewClient(transport, channels, requests)
	defer client.Close()
	transfer, err := sftp.NewClient(client)
	if err != nil {
		return "", remoteError(ctx, err, "cannot open an SFTP session")
	}
	defer transfer.Close()

	resolved, err := remotePath(transfer, n.DefaultCWD, filename)
	if err != nil {
		return "", remoteError(ctx, err, "cannot resolve the remote file path")
	}
	info, err := transfer.Stat(resolved)
	if err != nil {
		return "", remoteError(ctx, err, "cannot stat the remote file")
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("path is not a regular remote file")
	}
	file, err := transfer.Open(resolved)
	if err != nil {
		return "", remoteError(ctx, err, "cannot open the remote file for reading")
	}
	defer file.Close()
	text, err := numberedLines(file, offset, limit)
	if err != nil {
		return "", remoteError(ctx, err, "cannot read the remote file")
	}
	return text, nil
}

func remoteError(ctx context.Context, err error, message string) error {
	var network net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return errors.New("SSH/SFTP request timed out")
	case ctx.Err() != nil:
		return errors.New("SSH/SFTP request canceled")
	case errors.Is(err, errHostKey), errors.Is(err, errBudget):
		return err
	case errors.Is(err, os.ErrNotExist):
		return errors.New("remote file does not exist")
	case errors.Is(err, os.ErrPermission):
		return errors.New("permission denied by the remote file server")
	default:
		return errors.New(message)
	}
}

func checkRemotePath(value string) error {
	if len(value) > 4096 || strings.ContainsRune(value, 0) {
		return errors.New("invalid remote file path")
	}
	if strings.HasPrefix(value, "~") && value != "~" && !strings.HasPrefix(value, "~/") {
		return errors.New("SFTP supports only the current user's home directory")
	}
	return nil
}

func remotePath(client *sftp.Client, cwd, filename string) (string, error) {
	if path.IsAbs(filename) {
		return path.Clean(filename), nil
	}
	if path.IsAbs(cwd) && !strings.HasPrefix(filename, "~") {
		return path.Join(cwd, filename), nil
	}

	home, err := client.RealPath(".")
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(filename, "~") {
		return path.Join(home, strings.TrimPrefix(filename, "~")), nil
	}
	return path.Join(home, strings.TrimPrefix(cwd, "~"), filename), nil
}

func numberedLines(file io.Reader, offset, limit int) (string, error) {
	reader := bufio.NewReader(io.LimitReader(file, maxScannedBytes+1))
	var output strings.Builder
	var consumed int
	for number := 1; number < offset+limit; number++ {
		line, err := reader.ReadString('\n')
		consumed += len(line)
		if consumed > maxScannedBytes {
			return "", errBudget
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		if number >= offset && line != "" {
			line = strings.ToValidUTF8(strings.TrimSuffix(line, "\n"), "\uFFFD")
			fmt.Fprintf(&output, "%6d\t%s\n", number, line)
			if output.Len() >= maxOutputBytes {
				const suffix = "\n…[output truncated]\n"
				cut := maxOutputBytes - len(suffix)
				text := output.String()
				for !utf8.RuneStart(text[cut]) {
					cut--
				}
				return text[:cut] + suffix, nil
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	if output.Len() == 0 {
		return "(empty)", nil
	}
	return output.String(), nil
}
