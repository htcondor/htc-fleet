package server

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/mint"
)

// The journal's readers may not include machines: ALLOW_READ, and
// ALLOW_AUDIT where it is set, must not admit an identity of a machine's pool
// token, from any address, by an entry with a user part. READ through
// another level, and an entry that names only a host or a network, are
// warned of.
func TestAuditReadersExcludeMachines(t *testing.T) {
	const hosts = " by an entry that names only a host or a network"
	for _, c := range []struct {
		config  string
		refused string // the start of the refusal, "" for none
		warned  string // the start of the warning, "" for none
	}{
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = auditd@example.org\n", "", ""},
		{"ALLOW_READ = auditd@example.org\n", "", ""},
		{"ALLOW_READ = auditd@example.org/192.0.2.1, auditd@example.org/192.0.2.0/24\nALLOW_AUDIT = auditd@example.org\n", "", ""},
		{"ALLOW_READ = *@cm.example.org\nDENY_READ = fleet-*@cm.example.org\nALLOW_AUDIT = auditd@example.org\n", "", ""},
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = *\nALLOW_AUDIT_FLEETD = auditd@example.org\n", "", ""},
		{"ALLOW_READ = *\n", "ALLOW_READ gives READ to " + testMachine, ""},
		{"ALLOW_READ = *@cm.example.org\n", "ALLOW_READ gives READ", ""},
		{"ALLOW_READ = FLEET-*@CM.EXAMPLE.ORG\n", "ALLOW_READ gives READ", ""},
		{"ALLOW_READ = auditd@example.org, *@cm.example.org/192.0.2.0/24\n", "ALLOW_READ gives READ", ""},
		{"ALLOW_READ = *@cm.example.org/192.0.2.1\n", "ALLOW_READ gives READ", ""},
		{"ALLOW_READ_FLEETD = *@cm.example.org\nALLOW_READ = auditd@example.org\n", "ALLOW_READ_FLEETD gives READ", ""},
		{"FLEETD.ALLOW_READ = *@cm.example.org\nALLOW_READ = auditd@example.org\n", "ALLOW_READ gives READ", ""},
		{"ALLOW_DEFAULT = *\n", "ALLOW_DEFAULT gives READ", ""},
		{"ALLOW_READ = *@cm.example.org\nDENY_READ = fleet-*@cm.example.org/192.0.2.0/24\n", "ALLOW_READ gives READ", ""},
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = *@cm.example.org\n", "ALLOW_AUDIT admits " + testMachine, ""},
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT_FLEETD = *\nALLOW_AUDIT = auditd@example.org\n", "ALLOW_AUDIT_FLEETD admits", ""},
		{"ALLOW_READ = auditd@example.org\nALLOW_DAEMON = *@cm.example.org/*\n", "",
			"ALLOW_DAEMON gives DAEMON, and so READ, to " + testMachine + ", an identity"},
		{"ALLOW_READ = auditd@example.org\nALLOW_ADVERTISE_STARTD = *@cm.example.org\nALLOW_AUDIT = auditd@example.org\n", "",
			"ALLOW_ADVERTISE_STARTD gives ADVERTISE_STARTD, and so READ, to " + testMachine + ", an identity"},
		{"ALLOW_READ = 192.0.2.0/24\n", "", "ALLOW_READ gives READ" + hosts + " to " + testMachine},
		{"ALLOW_READ = auditd@example.org, 192.0.2.*\nALLOW_AUDIT = auditd@example.org\n", "", "ALLOW_READ gives READ" + hosts + " to " + testMachine},
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = auditd@example.org, */192.0.2.0/24\n", "", "ALLOW_AUDIT admits" + hosts + " " + testMachine},
		{"ALLOW_READ = auditd@example.org\nALLOW_WRITE = 192.0.2.1\n", "", "ALLOW_WRITE gives WRITE, and so READ," + hosts + ", to " + testMachine},
	} {
		cc := auditConfig(t, false, "SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS\n"+c.config)
		_, _, warnings, err := auditSecurity(cc, testMachine)
		switch {
		case c.refused == "" && err != nil:
			t.Errorf("%q: %v", c.config, err)
		case c.refused != "" && (err == nil || !strings.HasPrefix(err.Error(), "the audit reader: "+c.refused)):
			t.Errorf("%q: got %v, want %q", c.config, err, c.refused)
		case c.warned == "" && len(warnings) != 0:
			t.Errorf("%q: warned %q", c.config, warnings)
		case c.warned != "" && (len(warnings) != 1 || !strings.HasPrefix(warnings[0], "the audit reader: "+c.warned)):
			t.Errorf("%q: warned %q, want %q", c.config, warnings, c.warned)
		}
	}
}

// htc-fleetd does not start with an audit reader that machines could read,
// and starts as it is deployed.
func TestAuditReaderRefusesMachines(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys")
	must(t, os.Mkdir(keys, 0o700))
	must(t, mint.CreateKey(filepath.Join(keys, "fleet-key")))
	const sec = "SEC_DEFAULT_AUTHENTICATION = REQUIRED\nSEC_DEFAULT_AUTHENTICATION_METHODS = TOKEN\n" +
		"SEC_DEFAULT_ENCRYPTION = REQUIRED\nSEC_DEFAULT_INTEGRITY = REQUIRED\n"
	tokens := "TRUST_DOMAIN = cm.example.org\nSEC_PASSWORD_DIRECTORY = " + keys + "\nFLEETD_POOL_TOKENS = True\n" +
		"FLEETD.SEC_TOKEN_ISSUER_KEY = fleet-key\nFLEETD_POOL_TOKEN_IDENTITY = fleet-{host}@$(TRUST_DOMAIN)\n" + sec
	for _, c := range []struct {
		name, config, refused, warned string
		noReader                      bool
	}{
		{"deployed", tokens + "ALLOW_READ = auditd@example.org\nALLOW_AUDIT = auditd@example.org\n", "", "", false},
		{"READ", tokens + "ALLOW_READ = *@$(TRUST_DOMAIN)\nALLOW_AUDIT = auditd@example.org\n", "ALLOW_READ gives READ to fleet-h-", "", false},
		{"AUDIT", tokens + "ALLOW_READ = auditd@example.org\nALLOW_AUDIT = fleet-*@cm.example.org\n", "ALLOW_AUDIT admits fleet-h-", "", false},
		{"tokens off", "TRUST_DOMAIN = cm.example.org\n" + sec + "ALLOW_READ = *@cm.example.org\n", "ALLOW_READ gives READ to h-", "", false},
		{"no reader", tokens + "ALLOW_READ = *\n", "", "", true},
		{"implied READ", tokens + "ALLOW_READ = auditd@example.org\nALLOW_ADVERTISE_STARTD = *@$(TRUST_DOMAIN)\nALLOW_AUDIT = auditd@example.org\n",
			"", "ALLOW_ADVERTISE_STARTD gives ADVERTISE_STARTD, and so READ, to fleet-h-", false},
		{"a network", tokens + "ALLOW_READ = auditd@example.org, 192.0.2.0/24\nALLOW_AUDIT = auditd@example.org\n",
			"", "ALLOW_READ gives READ by an entry that names only a host or a network to fleet-h-", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := fleetdConf(t) + c.config
			if c.noReader {
				text = strings.Replace(text, "FLEETD_COMMAND_LISTEN_ADDR", "# FLEETD_COMMAND_LISTEN_ADDR", 1)
			}
			file := filepath.Join(t.TempDir(), "htc-fleetd.conf")
			must(t, os.WriteFile(file, []byte(text), 0o600))
			cfg, err := config.Load(file)
			if err != nil {
				t.Fatal(err)
			}
			warnings, err := CheckAuditReader(cfg)
			switch {
			case c.refused == "" && err != nil:
				t.Error(err)
			case c.refused != "" && (err == nil || !strings.Contains(err.Error(), c.refused)):
				t.Errorf("got %v, want %q", err, c.refused)
			case c.warned == "" && len(warnings) != 0:
				t.Errorf("warned %q", warnings)
			case c.warned != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], c.warned)):
				t.Errorf("warned %q, want %q", warnings, c.warned)
			}
		})
	}
}

// syncBuffer is a buffer that a logger and a test may share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// What is warned of, the service logs when it starts, and serves the journal.
func TestAuditReaderWarnsAtStart(t *testing.T) {
	for name, c := range map[string]struct{ config, warned string }{
		"implied READ": {"ALLOW_ADVERTISE_STARTD = *@pool.example.org\n",
			"ALLOW_ADVERTISE_STARTD gives ADVERTISE_STARTD, and so READ, to h-"},
		"a network": {"ALLOW_READ = auditd@example.org, 192.0.2.0/24\n",
			"ALLOW_READ gives READ by an entry that names only a host or a network to h-"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := &syncBuffer{}
			f := newFleet(t, withPoolTokens, func(f *fleet) {
				file := filepath.Join(t.TempDir(), "condor_config")
				must(t, os.WriteFile(file, []byte("SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS\n"+
					"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = auditd@example.org\n"+c.config), 0o600))
				// The listener is the service's own, held while it serves.
				f.cfg.Audit = config.Audit{ReadAddress: "127.0.0.1:0", CondorConfig: file}
				f.opts.Logger = slog.New(slog.NewTextHandler(io.MultiWriter(logs, t.Output()), nil))
			})
			if f.srv.reader == nil {
				t.Fatal("the journal is not served")
			}
			if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, c.warned) {
				t.Errorf("no warning %q in\n%s", c.warned, out)
			}
		})
	}
}
