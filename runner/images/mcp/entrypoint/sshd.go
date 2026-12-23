// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"net"
	"path/filepath"
	"sort"
	"strings"
)

// sessionEnvSkip lists variables sshd sets per login, or that only the
// entrypoint should see.
var sessionEnvSkip = map[string]bool{
	"HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "MAIL": true,
	"PWD": true, "OLDPWD": true, "SHLVL": true, "TERM": true, "_": true,
}

// sessionEnv picks the image environment (PATH, toolchain homes, ...) to pass
// to logins: sshd does not inherit it, so without it a shell would lack the tools.
func sessionEnv(environ []string) []string {
	var out []string
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || sessionEnvSkip[k] || strings.HasPrefix(k, "RISE_RISCV_RUNNER_") {
			continue
		}
		if strings.ContainsAny(k, " \t\"\\") || strings.ContainsAny(v, "\"\\\r\n") {
			continue
		}
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func sshdConfig(cfg Config, s *Secrets, env []string) (string, error) {
	host, port, err := net.SplitHostPort(cfg.SSHDAddr)
	if err != nil {
		return "", fmt.Errorf("sshd address %q: %w", cfg.SSHDAddr, err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Port %s\n", port)
	fmt.Fprintf(&b, "ListenAddress %s\n", host)
	fmt.Fprintf(&b, "HostKey %s\n", s.HostKeyPath)
	fmt.Fprintf(&b, "AuthorizedKeysFile %s\n", s.AuthorizedKeysPath)
	fmt.Fprintf(&b, "PidFile %s\n", filepath.Join(cfg.StateDir, "sshd.pid"))
	b.WriteString("UsePAM no\n")
	b.WriteString("PasswordAuthentication no\n")
	b.WriteString("KbdInteractiveAuthentication no\n")
	fmt.Fprintf(&b, "AllowUsers %s\n", cfg.Owner)
	b.WriteString("Subsystem sftp internal-sftp\n")
	if len(env) > 0 {
		// sshd keeps only the first SetEnv line, so all variables share one.
		b.WriteString("SetEnv")
		for _, kv := range env {
			fmt.Fprintf(&b, " \"%s\"", kv)
		}
		b.WriteString("\n")
	}
	return b.String(), nil
}
