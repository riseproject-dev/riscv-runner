// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/riseproject-dev/riscv-runner/control-plane/internal"
)

const podLoginUser = "runner"

// knownHostsFile is shared by every machine so one file pins the jumpbox and
// all pods.
const knownHostsFile = "~/.ssh/rise-riscv-runner_known_hosts"

// Machine is the machine object returned by the MCP tools.
type Machine struct {
	MachineID     string  `json:"machine_id" jsonschema:"machine handle, also the SSH host name"`
	Config        string  `json:"config"`
	Status        string  `json:"status" jsonschema:"provisioning, ready, finished or failed"`
	CreatedAt     string  `json:"created_at"`
	ReadyAt       *string `json:"ready_at"`
	TunnelSeenAt  *string `json:"tunnel_seen_at" jsonschema:"last time the machine reported its tunnel up"`
	LeaseDeadline string  `json:"lease_deadline" jsonschema:"the machine is reclaimed after this unless renewed"`
	HardDeadline  string  `json:"hard_deadline" jsonschema:"the lease is never renewed past this"`
	FinishReason  *string `json:"finish_reason" jsonschema:"released, lease_expired, max_lifetime, pod_failed or no_capacity"`
}

// Connection is returned once, by allocate, and is never retrievable later.
type Connection struct {
	User        string `json:"user"`
	Host        string `json:"host"`
	Jumpbox     string `json:"jumpbox"`
	JumpboxPort int    `json:"jumpbox_port"`
	PrivateKey  string `json:"private_key"`
	PublicKey   string `json:"public_key"`
	KnownHosts  string `json:"known_hosts"`
	SSHConfig   string `json:"ssh_config"`
	// SSHConfigWebSocket replaces SSHConfig on networks that only let HTTPS out.
	SSHConfigWebSocket string `json:"ssh_config_websocket,omitempty"`
	Instruction        string `json:"instructions"`
}

func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

func toMachine(m internal.MCPMachine) Machine {
	out := Machine{
		MachineID:     m.PodName,
		Config:        m.Config,
		Status:        string(m.Status),
		CreatedAt:     formatTime(m.CreatedAt),
		ReadyAt:       formatTimePtr(m.ReadyAt),
		TunnelSeenAt:  formatTimePtr(m.TunnelSeenAt),
		LeaseDeadline: formatTime(m.LeaseDeadline),
		HardDeadline:  formatTime(m.HardDeadline),
	}
	if m.FinishReason != nil {
		r := string(*m.FinishReason)
		out.FinishReason = &r
	}
	return out
}

// knownHostsName is how OpenSSH names a host in known_hosts: bare for port
// 22, "[host]:port" otherwise.
func knownHostsName(host string, port int) string {
	if port == 22 {
		return host
	}
	return "[" + host + "]:" + strconv.Itoa(port)
}

// buildConnection renders everything an agent needs to reach the pod. The
// ProxyCommand repeats the identity and known_hosts options because
// OpenSSH does not apply -i/-o to a -J jump hop.
func buildConnection(cfg Config, podName string, agent keyPair, hostKey string) Connection {
	keyFile := "~/.ssh/" + podName

	var kh strings.Builder
	for _, k := range cfg.JBHostKeys {
		fmt.Fprintf(&kh, "%s %s\n", knownHostsName(cfg.JBHost, cfg.JBPort), k)
	}
	fmt.Fprintf(&kh, "%s %s\n", podName, hostKey)

	portFlag := ""
	if cfg.JBPort != 22 {
		portFlag = " -p " + strconv.Itoa(cfg.JBPort)
	}
	sshConfig := func(jumpOpts string) string {
		return fmt.Sprintf(`Host %[1]s
  User %[2]s
  IdentityFile %[3]s
  IdentitiesOnly yes
  UserKnownHostsFile %[4]s
  StrictHostKeyChecking yes
  ServerAliveInterval 60
  ProxyCommand ssh -i %[3]s -o IdentitiesOnly=yes -o UserKnownHostsFile=%[4]s -o StrictHostKeyChecking=yes%[5]s%[6]s -W %%h:%%p jump@%[7]s
`, podName, podLoginUser, keyFile, knownHostsFile, portFlag, jumpOpts, cfg.JBHost)
	}
	instruction := fmt.Sprintf("Write private_key to %[1]s (0600), append known_hosts to %[2]s, "+
		"add ssh_config to ~/.ssh/config, then: ssh %[3]s", keyFile, knownHostsFile, podName)

	// The jump hop keeps its host name and port, so the same known_hosts
	// line pins the jumpbox whichever way its bytes travel.
	sshConfigWS := ""
	if cfg.JBWSURL != "" {
		sshConfigWS = sshConfig(fmt.Sprintf(` -o 'ProxyCommand=websocat --binary -H="Authorization: Bearer %s" - %s'`,
			agent.Fingerprint, cfg.JBWSURL))
		instruction += ". If the jumpbox port is unreachable (network that only lets HTTPS out), " +
			"install websocat and use ssh_config_websocket in place of ssh_config"
	}

	return Connection{
		User:        podLoginUser,
		Host:        podName,
		Jumpbox:     cfg.JBHost,
		JumpboxPort: cfg.JBPort,
		PrivateKey:  string(agent.PrivatePEM),
		PublicKey:   agent.Authorized,
		KnownHosts:  kh.String(),
		SSHConfig:   sshConfig(""),

		SSHConfigWebSocket: sshConfigWS,
		Instruction:        instruction,
	}
}
