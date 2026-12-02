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
	maxSFTPReadBytes = 1 << 20
	maxOutputRunes   = 30_000
)

var errReadViaShell = errors.New("file exceeds direct SFTP read size threshold")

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

func skipLine(reader *bufio.Reader) (bool, error) {
	for {
		_, err := reader.ReadSlice('\n')
		if err == nil {
			return false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		return false, err
	}
}

func truncateRunes(s string, maxRunes int) string {
	end := 0
	for range maxRunes {
		if end >= len(s) {
			break
		}
		_, size := utf8.DecodeRuneInString(s[end:])
		end += size
	}
	return s[:end]
}

func numberedLines(file io.Reader, offset, limit int) (string, error) {
	reader := bufio.NewReaderSize(file, 32*1024)
	for number := 1; number < offset; number++ {
		eof, err := skipLine(reader)
		if err != nil {
			return "", err
		}
		if eof {
			return "(empty)", nil
		}
	}
	const suffix = "\n…[output truncated]\n"
	suffixRunes := utf8.RuneCountInString(suffix)
	var output strings.Builder
	outputRunes := 0
	for number := offset; number < offset+limit; number++ {
		r, _, err := reader.ReadRune()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", err
		}
		prefix := fmt.Sprintf("%6d\t", number)
		output.WriteString(prefix)
		outputRunes += len(prefix)
		eof := false
		for {
			if r == '\n' {
				break
			}
			output.WriteRune(r)
			outputRunes++
			if outputRunes > maxOutputRunes {
				return truncateRunes(output.String(), maxOutputRunes-suffixRunes) + suffix, nil
			}
			r, _, err = reader.ReadRune()
			if errors.Is(err, io.EOF) {
				eof = true
				break
			}
			if err != nil {
				return "", err
			}
		}
		output.WriteByte('\n')
		outputRunes++
		if outputRunes > maxOutputRunes {
			return truncateRunes(output.String(), maxOutputRunes-suffixRunes) + suffix, nil
		}
		if eof {
			break
		}
	}
	if output.Len() == 0 {
		return "(empty)", nil
	}
	return output.String(), nil
}
