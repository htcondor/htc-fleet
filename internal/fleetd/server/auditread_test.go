package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/mint"
)

// The journal's readers may not include machines: READ, and ALLOW_AUDIT where
// it is set, must not admit an identity of a machine's pool token, from any
// address.
func TestAuditReadersExcludeMachines(t *testing.T) {
	for _, c := range []struct {
		config, knob string // knob is the setting named in the refusal, "" for none
	}{
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = auditd@example.org\n", ""},
		{"ALLOW_READ = auditd@example.org\nALLOW_DAEMON = *@cm.example.org/*\n", "ALLOW_DAEMON gives DAEMON, and so READ,"},
		{"ALLOW_READ = auditd@example.org\n", ""},
		{"ALLOW_READ = auditd@example.org/192.0.2.1, auditd@example.org/192.0.2.0/24\nALLOW_AUDIT = auditd@example.org\n", ""},
		{"ALLOW_READ = *@cm.example.org\nDENY_READ = fleet-*@cm.example.org\nALLOW_AUDIT = auditd@example.org\n", ""},
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = *\nALLOW_AUDIT_FLEETD = auditd@example.org\n", ""},
		{"ALLOW_READ = *\n", "ALLOW_READ"},
		{"ALLOW_READ = *@cm.example.org\n", "ALLOW_READ"},
		{"ALLOW_READ = FLEET-*@CM.EXAMPLE.ORG\n", "ALLOW_READ"},
		{"ALLOW_READ = auditd@example.org, *@cm.example.org/192.0.2.0/24\n", "ALLOW_READ"},
		{"ALLOW_READ = *@cm.example.org/192.0.2.1\n", "ALLOW_READ"},
		{"ALLOW_READ = 192.0.2.0/24\n", "ALLOW_READ"},
		{"ALLOW_READ = 192.0.2.*\n", "ALLOW_READ"},
		{"ALLOW_READ_FLEETD = *@cm.example.org\nALLOW_READ = auditd@example.org\n", "ALLOW_READ_FLEETD"},
		{"FLEETD.ALLOW_READ = *@cm.example.org\nALLOW_READ = auditd@example.org\n", "ALLOW_READ"},
		{"ALLOW_DEFAULT = *\n", "ALLOW_DEFAULT"},
		{"ALLOW_READ = *@cm.example.org\nDENY_READ = fleet-*@cm.example.org/192.0.2.0/24\n", "ALLOW_READ"},
		{"ALLOW_READ = auditd@example.org\nALLOW_ADVERTISE_STARTD = *@cm.example.org\n", "ALLOW_ADVERTISE_STARTD gives ADVERTISE_STARTD, and so READ,"},
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT = *@cm.example.org\n", "ALLOW_AUDIT"},
		{"ALLOW_READ = auditd@example.org\nALLOW_AUDIT_FLEETD = *\nALLOW_AUDIT = auditd@example.org\n", "ALLOW_AUDIT_FLEETD"},
	} {
		cc := auditConfig(t, false, "SEC_DEFAULT_AUTHENTICATION_METHODS = IDTOKENS\n"+c.config)
		_, _, err := auditSecurity(cc, testMachine)
		switch {
		case c.knob == "" && err != nil:
			t.Errorf("%q: %v", c.config, err)
		case c.knob == "":
		case err == nil:
			t.Errorf("%q: a machine may read the journal", c.config)
		case !strings.Contains(err.Error(), "reader: "+c.knob) || !strings.Contains(err.Error(), testMachine):
			t.Errorf("%q: %v", c.config, err)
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
		name, config, refused string
		noReader              bool
	}{
		{"deployed", tokens + "ALLOW_READ = auditd@example.org\nALLOW_AUDIT = auditd@example.org\n", "", false},
		{"READ", tokens + "ALLOW_READ = *@$(TRUST_DOMAIN)\nALLOW_AUDIT = auditd@example.org\n", "ALLOW_READ gives READ to fleet-h-", false},
		{"AUDIT", tokens + "ALLOW_READ = auditd@example.org\nALLOW_AUDIT = fleet-*@cm.example.org\n", "ALLOW_AUDIT admits fleet-h-", false},
		{"tokens off", "TRUST_DOMAIN = cm.example.org\n" + sec + "ALLOW_READ = *@cm.example.org\n", "ALLOW_READ gives READ to h-", false},
		{"no reader", tokens + "ALLOW_READ = *\n", "", true},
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
			err = CheckAuditReader(cfg)
			switch {
			case c.refused == "" && err != nil:
				t.Error(err)
			case c.refused == "":
			case err == nil || !strings.Contains(err.Error(), c.refused):
				t.Errorf("got %v, want %q", err, c.refused)
			}
		})
	}
}
