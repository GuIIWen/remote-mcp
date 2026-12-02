package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/pkg/sftp"
)

const (
	maxScannedBytes = 1 << 20
	maxOutputBytes  = 30_000
)

var errBudget = errors.New("file scan exceeded the 1 MiB byte budget")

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
