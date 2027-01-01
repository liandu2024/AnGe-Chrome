package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"ange-chrome/internal/auth"
	"ange-chrome/internal/server"
)

func TestOfflineCLI(t *testing.T) {
	// Run only the offline subcommands in a child process so exit codes,
	// stdin and stdout are checked without initializing a gateway.
	if len(os.Args) == 5 && os.Args[2] == "--" && os.Args[3] == "hash-password" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		os.Exit(0)
	}
	if len(os.Args) == 4 && os.Args[2] == "--" && os.Args[3] == "--version" {
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		os.Exit(0)
	}
	run := func(stdin string, args ...string) (string, error) {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestOfflineCLI$", "--"}, args...)...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	if version, err := run("", "--version"); err != nil || version != "ange-chrome "+server.Version {
		t.Fatalf("version=%q, err=%v", version, err)
	}
	const sample = "offline-test-password"
	if encoded, err := run(sample+"\r\n", "hash-password", "-"); err != nil || !auth.VerifyPassword(sample, encoded) {
		t.Fatalf("stdin hash did not verify, err=%v", err)
	}
	if out, err := run("\n", "hash-password", "-"); err == nil || out != "" {
		t.Fatal("empty password must fail without printing a hash")
	}
}
