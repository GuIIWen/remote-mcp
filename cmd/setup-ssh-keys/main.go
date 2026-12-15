package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

type nodeFields struct {
	IP          *string `yaml:"ip"`
	Port        *int    `yaml:"port"`
	User        *string `yaml:"user"`
	Password    *string `yaml:"password"`
	Fingerprint *string `yaml:"host_key_sha256"`
}

var dnsNodeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

type node struct {
	name, address, user, password, fingerprint string
}

type settings struct {
	nodesFile, only, keyPath, knownHosts string
	concurrency, retries                 int
	timeout                              time.Duration
}

type nodeResult struct {
	node     node
	attempts int
	notes    string
	failures []error
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals()...)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func parseArgs(args []string, home string, diagnostics io.Writer) (settings, error) {
	flags := flag.NewFlagSet("setup-ssh-keys", flag.ContinueOnError)
	flags.SetOutput(diagnostics)
	var out settings
	var timeout float64
	flags.StringVar(&out.only, "only", "", "comma-separated names to process")
	flags.StringVar(&out.keyPath, "key", filepath.Join(home, ".ssh", "id_ed25519"), "local private key path")
	flags.StringVar(&out.knownHosts, "known-hosts", filepath.Join(home, ".ssh", "known_hosts"), "trusted host-key file")
	flags.IntVar(&out.concurrency, "concurrency", 5, "maximum concurrent nodes")
	flags.IntVar(&out.retries, "retries", 3, "maximum attempts for a pre-authentication transport failure")
	flags.Float64Var(&timeout, "timeout", 15, "connection and command timeout in seconds")
	flags.Usage = func() {
		fmt.Fprintln(diagnostics, "Usage: setup-ssh-keys nodes.yaml [options]")
		flags.PrintDefaults()
	}
	// Keep the existing Python CLI's documented positional-first syntax.
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string(nil), args[1:]...), args[0])
	}
	if err := flags.Parse(args); err != nil {
		return out, err
	}
	if flags.NArg() != 1 {
		return out, errors.New("exactly one nodes YAML file is required")
	}
	if out.concurrency < 1 || out.retries < 1 || timeout <= 0 || math.IsNaN(timeout) || math.IsInf(timeout, 0) || timeout >= float64(math.MaxInt64)/float64(time.Second) {
		return out, errors.New("concurrency, retries, and timeout must be positive and finite")
	}
	out.timeout = time.Duration(timeout * float64(time.Second))
	if out.timeout <= 0 {
		return out, errors.New("timeout is too small")
	}
	out.nodesFile = flags.Arg(0)
	return out, nil
}

func pick[T any](value, fallback *T, defaultValue T) T {
	if value != nil {
		return *value
	}
	if fallback != nil {
		return *fallback
	}
	return defaultValue
}

func loadNodes(filename string) ([]node, error) {
	raw, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Defaults nodeFields            `yaml:"defaults"`
		Nodes    map[string]nodeFields `yaml:"nodes"`
	}
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		// YAML parser errors may include password material from the input.
		return nil, errors.New("invalid nodes YAML")
	}
	if len(parsed.Nodes) == 0 {
		return nil, errors.New("nodes must contain at least one named node")
	}
	names := make([]string, 0, len(parsed.Nodes))
	for name := range parsed.Nodes {
		names = append(names, name)
	}
	sort.Strings(names)
	var invalid []error
	var result []node
	for _, name := range names {
		config := parsed.Nodes[name]
		ip := strings.TrimSpace(pick(config.IP, parsed.Defaults.IP, ""))
		user := strings.TrimSpace(pick(config.User, parsed.Defaults.User, ""))
		port := pick(config.Port, parsed.Defaults.Port, 22)
		password := pick(config.Password, parsed.Defaults.Password, "")
		fingerprint := strings.TrimSpace(pick(config.Fingerprint, parsed.Defaults.Fingerprint, ""))
		if name == "" || strings.ContainsAny(name, "\r\n\x00") ||
			(net.ParseIP(ip) == nil && !dnsNodeName.MatchString(ip)) || user == "" || strings.ContainsAny(user, "\r\n\x00") ||
			port < 1 || port > 65535 {
			invalid = append(invalid, fmt.Errorf("%q: missing or invalid node name, IP, port, or user", name))
			continue
		}
		if fingerprint != "" && !validFingerprint(fingerprint) {
			invalid = append(invalid, fmt.Errorf("%q: host_key_sha256 must be a SHA256 fingerprint", name))
			continue
		}
		result = append(result, node{name, net.JoinHostPort(ip, strconv.Itoa(port)), user, password, fingerprint})
	}
	return result, errors.Join(invalid...)
}

func validFingerprint(text string) bool {
	digest, ok := strings.CutPrefix(text, "SHA256:")
	raw, err := base64.RawStdEncoding.DecodeString(digest)
	return ok && err == nil && len(raw) == 32 && base64.RawStdEncoding.EncodeToString(raw) == digest
}

func selectNodes(nodes []node, only string) ([]node, error) {
	if only == "" {
		return nodes, nil
	}
	desired := map[string]bool{}
	for s := range strings.SplitSeq(only, ",") {
		if s = strings.TrimSpace(s); s != "" {
			desired[s] = true
		}
	}
	if len(desired) == 0 {
		return nil, errors.New("--only did not name any nodes")
	}
	var selected []node
	for _, n := range nodes {
		if desired[n.name] {
			delete(desired, n.name)
			selected = append(selected, n)
		}
	}
	if len(desired) != 0 {
		var missing []string
		for name := range desired {
			missing = append(missing, name)
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("--only named unconfigured nodes: %s", strings.Join(missing, ", "))
	}
	return selected, nil
}

func readSecret(writer io.Writer, label string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", errors.New("a terminal is required for interactive credentials")
	}
	fmt.Fprint(writer, label)
	raw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(writer)
	return string(raw), err
}

func loadSigningKey(filename string, diagnostics io.Writer) (ssh.Signer, string, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, "", err
	}
	signer, err := ssh.ParsePrivateKey(data)
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		secret, readErr := readSecret(diagnostics, "Private key passphrase: ")
		if readErr != nil {
			return nil, "", readErr
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase(data, []byte(secret))
	}
	if err != nil {
		return nil, "", errors.New("cannot parse the local SSH private key")
	}
	pubPath := filename + ".pub"
	pub, err := os.ReadFile(pubPath)
	if os.IsNotExist(err) {
		return signer, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
	}
	if err != nil {
		return nil, "", err
	}
	publicKey, _, options, rest, err := ssh.ParseAuthorizedKey(pub)
	if err != nil || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 || !bytes.Equal(publicKey.Marshal(), signer.PublicKey().Marshal()) {
		return nil, "", errors.New("public key file is invalid or does not match the private key")
	}
	line := strings.TrimSpace(string(pub))
	if strings.ContainsAny(line, "\r\n\x00") {
		return nil, "", errors.New("public key file must contain a single key line")
	}
	return signer, line, nil
}

func run(ctx context.Context, args []string, output, diagnostics io.Writer) int {
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	opts, err := parseArgs(args, home, diagnostics)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	nodes, err := loadNodes(opts.nodesFile)
	if err == nil {
		nodes, err = selectNodes(nodes, opts.only)
	}
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	signer, line, err := loadSigningKey(opts.keyPath, diagnostics)
	if err != nil {
		fmt.Fprintf(diagnostics, "Cannot load local key: %v\n", err)
		return 2
	}
	for i := range nodes {
		if nodes[i].password == "" {
			nodes[i].password, err = readSecret(diagnostics, fmt.Sprintf("%s password: ", nodes[i].name))
			if err != nil {
				fmt.Fprintln(diagnostics, err)
				return 2
			}
		}
	}
	fmt.Fprintf(output, "Processing %d explicitly configured node(s), concurrency %d.\n", len(nodes), opts.concurrency)
	trust := &trustStore{path: opts.knownHosts}
	results := provisionNodes(ctx, nodes, signer, line, opts, trust)
	success := 0
	for _, res := range results {
		if res.notes != "" {
			success++
			fmt.Fprintf(output, "  OK   %-12s %s after %d attempt(s)\n", res.node.name, res.notes, res.attempts)
			continue
		}
		fmt.Fprintf(output, "  FAIL %-12s after %d attempt(s)\n", res.node.name, res.attempts)
		for _, err := range res.failures {
			fmt.Fprintf(output, "       %v\n", err)
		}
	}
	fmt.Fprintf(output, "Success: %d. Failed: %d.\n", success, len(results)-success)
	if success != len(results) {
		return 1
	}
	return 0
}

func provisionNodes(ctx context.Context, nodes []node, signer ssh.Signer, line string, opts settings, trust *trustStore) []nodeResult {
	pending := make(chan int)
	results := make([]nodeResult, len(nodes))
	var workers sync.WaitGroup
	for range min(opts.concurrency, len(nodes)) {
		workers.Go(func() {
			for i := range pending {
				results[i] = provisionNode(ctx, nodes[i], signer, line, opts, trust)
			}
		})
	}
	for i := range nodes {
		pending <- i
	}
	close(pending)
	workers.Wait()
	return results
}
