package server

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/audit"
	"github.com/htcondor/golang-htcondor/authz"
	condorconfig "github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/config"
	"github.com/htcondor/htc-fleet/internal/fleetd/secret"
	"golang.org/x/net/netutil"
)

// auditReader serves the journal to HTCondor's audit collector, with the
// command AUDIT_READ and no other. Who may read it is decided by HTCondor's
// configuration: ALLOW_AUDIT_FLEETD or ALLOW_AUDIT, or, without those, the
// level DAEMON.
type auditReader struct{ srv *cedarserver.Server }

// auditSecurity is how the reader authenticates and authorizes, from cfg.
// machine is an identity that a machine's pool token carries: the reader
// takes every key in SEC_PASSWORD_DIRECTORY, so the tokens authenticate to
// it, and the journal's readers may not include machines. The warnings are
// those of checkReaders.
func auditSecurity(cfg *condorconfig.Config, machine string) (*security.SecurityConfig, *authz.Policy, []string, error) {
	sec, err := htcondor.GetServerSecurityConfig(cfg, commands.AUDIT_READ, "DAEMON")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the audit reader's security settings: %w", err)
	}
	// A server presents no token, and the token directory is the collectors'.
	sec.Token, sec.TokenFile, sec.TokenDir = "", "", ""
	current := func() *condorconfig.Config { return cfg }
	sec.SciTokensMapper = htcondor.SciTokensMapper(current)
	sec.TokenRevoked = htcondor.TokenRevocationCheck(current)
	policy, err := authz.NewPolicy(cfg, config.Subsystem)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the audit reader's authorization: %w", err)
	}
	warnings, err := checkReaders(cfg, machine)
	if err != nil {
		return nil, nil, nil, err
	}
	return sec, policy, warnings, nil
}

// machineIdentity is the identity that cfg's pool tokens give a machine, for
// a host id made up for the purpose. cc is the reader's configuration.
func machineIdentity(cfg *config.Config, cc *condorconfig.Config) string {
	id := cfg.PoolTokens.Identity
	if strings.HasSuffix(id, "@") {
		// Pool tokens are off, and the trust domain was not read.
		for _, k := range []string{"TRUST_DOMAIN", "UID_DOMAIN"} {
			if v, ok := cc.Get(k); ok && v != "" {
				id += v
				break
			}
		}
	}
	return strings.Replace(id, "{host}", secret.HostID(), 1)
}

// checkReaders refuses a configuration in which an entry with a user part,
// from any address, admits machine to the journal: an entry of ALLOW_READ
// (or of ALLOW_DEFAULT, where ALLOW_READ is not set), of ALLOW_AUDIT_FLEETD
// or of ALLOW_AUDIT. Without the last two, the level DAEMON decides, which a
// pool token does not carry.
//
// It warns where machine has READ only through a level that implies READ,
// such as ALLOW_DAEMON or ALLOW_ADVERTISE_STARTD, or where an entry that
// names only a host or a network, which admits every user from it, would
// admit machine.
func checkReaders(cfg *condorconfig.Config, machine string) (warnings []string, err error) {
	policy := func(g authz.ConfigGetter) (*authz.Policy, error) {
		p, err := authz.NewPolicy(g, config.Subsystem)
		if err != nil {
			return nil, fmt.Errorf("the audit reader's authorization: %w", err)
		}
		return p, nil
	}
	const (
		why  = "an identity of machines' pool tokens, and the journal's readers may not include machines"
		warn = "an identity of machines' pool tokens, and the journal's readers should not include machines"
	)
	users, err := policy(anyAddress{cfg: cfg, usersOnly: true})
	if err != nil {
		return nil, err
	}
	read, err := policy(readOnly{anyAddress{cfg: cfg, usersOnly: true}})
	if err != nil {
		return nil, err
	}
	if read.Verify(authz.PermRead, nil, machine) {
		knob, _ := read.Knobs(authz.PermRead)
		return nil, fmt.Errorf("the audit reader: %s gives READ to %s, %s", knob, machine, why)
	}
	if users.AuditAccess("", machine) == authz.AuditAllowed {
		knob, _ := users.AuditKnobs()
		return nil, fmt.Errorf("the audit reader: %s admits %s, %s", knob, machine, why)
	}

	all, err := policy(anyAddress{cfg: cfg})
	if err != nil {
		return nil, err
	}
	readAll, err := policy(readOnly{anyAddress{cfg: cfg}})
	if err != nil {
		return nil, err
	}
	const hosts = " by an entry that names only a host or a network"
	switch {
	case users.Verify(authz.PermRead, nil, machine):
		warnings = append(warnings, fmt.Sprintf("the audit reader: %s to %s, %s", impliedRead(users, machine, ""), machine, warn))
	case readAll.Verify(authz.PermRead, nil, machine):
		k, _ := readAll.Knobs(authz.PermRead)
		warnings = append(warnings, fmt.Sprintf("the audit reader: %s gives READ%s to %s, %s", k, hosts, machine, warn))
	case all.Verify(authz.PermRead, nil, machine):
		warnings = append(warnings, fmt.Sprintf("the audit reader: %s to %s, %s", impliedRead(all, machine, hosts+","), machine, warn))
	}
	if all.AuditAccess("", machine) == authz.AuditAllowed {
		k, _ := all.AuditKnobs()
		warnings = append(warnings, fmt.Sprintf("the audit reader: %s admits%s %s, %s", k, hosts, machine, warn))
	}
	return warnings, nil
}

// impliesRead are the levels that imply READ.
var impliesRead = []authz.Perm{authz.PermDaemon, authz.PermAdministrator, authz.PermWrite, authz.PermNegotiator,
	authz.PermConfig, authz.PermAdvertiseStartd, authz.PermAdvertiseSchedd, authz.PermAdvertiseMaster}

// impliedRead says which setting gives machine a level that implies READ,
// and by is how.
func impliedRead(p *authz.Policy, machine, by string) string {
	for _, l := range impliesRead {
		if p.Verify(l, nil, machine) {
			k, _ := p.Knobs(l)
			return fmt.Sprintf("%s gives %s, and so READ,%s", k, l, by)
		}
	}
	return "a level that implies READ gives READ"
}

// readOnly is a configuration in which only ALLOW_READ, or ALLOW_DEFAULT in
// its place, gives READ: the levels that imply READ admit nobody.
type readOnly struct{ cfg authz.ConfigGetter }

func (r readOnly) Get(key string) (string, bool) {
	k := strings.TrimSuffix(strings.ToUpper(key), "_"+config.Subsystem)
	for _, l := range impliesRead {
		if k == "ALLOW_"+string(l) {
			return noOne, true
		}
	}
	return r.cfg.Get(key)
}

// noOne is an entry of an ALLOW_ or DENY_ list that matches nobody.
const noOne = "<nobody>@<nowhere>/*"

// anyAddress is a configuration in which each entry of ALLOW_ and DENY_ lists
// holds wherever a peer connects from, as a machine may connect from any
// address: an allow entry keeps its user and admits it from any host, and a
// deny entry that names a host is left out. With usersOnly, an allow entry
// that names only a host or a network, which admits every user from it, is
// left out too.
type anyAddress struct {
	cfg       authz.ConfigGetter
	usersOnly bool
}

func (a anyAddress) Get(key string) (string, bool) {
	v, ok := a.cfg.Get(key)
	k := strings.ToUpper(key)
	allow := strings.HasPrefix(k, "ALLOW_")
	if !ok || v == "" || (!allow && !strings.HasPrefix(k, "DENY_")) {
		return v, ok
	}
	var out []string
	for _, e := range strings.FieldsFunc(v, func(r rune) bool { return strings.ContainsRune(", \t\r\n", r) }) {
		if strings.HasPrefix(e, "+") {
			continue // a netgroup, which the policy does not read
		}
		user, host := splitEntry(e)
		anyHost := host == "*" || host == "*/*"
		switch {
		case allow && a.usersOnly && user == "*" && !anyHost:
		case allow:
			out = append(out, user+"/*")
		case anyHost:
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return noOne, true
	}
	return strings.Join(out, ", "), true
}

// splitEntry splits an entry of an ALLOW_ or DENY_ list into its user and
// host, as HTCondor does. An entry that could be a network or a user and a
// host is taken for a network, which admits every user from it.
func splitEntry(e string) (user, host string) {
	slash := strings.IndexByte(e, '/')
	switch {
	case slash < 0 && strings.Contains(e, "@"):
		return e, "*"
	case slash < 0:
		return "*", e
	case strings.Contains(e[slash+1:], "/"):
		return e[:slash], e[slash+1:] // user/network/mask
	case strings.IndexByte(e[:slash], '@') >= 0 || e[0] == '*':
		return e[:slash], e[slash+1:]
	}
	return "*", e
}

// CheckAuditReader reports whether the audit reader that cfg describes could
// serve, with what it warns of. It is nil if cfg has none.
func CheckAuditReader(cfg *config.Config) (warnings []string, err error) {
	if cfg.Audit.ReadAddress == "" {
		return nil, nil
	}
	cc, err := cfg.HTCondor()
	if err != nil {
		return nil, err
	}
	_, _, warnings, err = auditSecurity(cc, machineIdentity(cfg, cc))
	return warnings, err
}

// newAuditReader makes the reader, and logs the warnings of checkReaders.
func newAuditReader(cfg *condorconfig.Config, machine string, journal *audit.Journal, log *slog.Logger) (*auditReader, error) {
	sec, policy, warnings, err := auditSecurity(cfg, machine)
	if err != nil {
		return nil, err
	}
	for _, w := range warnings {
		log.Warn(w)
	}
	srv := cedarserver.New(sec)
	srv.SecurityConfigForCommand = func(int) *security.SecurityConfig { return sec }
	srv.HandshakeDeadline = htcondor.TCPSessionDeadline(cfg)
	srv.Authorizer = policy.Authorize
	srv.Audit = journal.Record // who read it, and who was refused
	audit.NewReadServer(journal, audit.DefaultMaxReaders).Register(srv, func() *authz.Policy { return policy })
	return &auditReader{srv: srv}, nil
}

// maxAuditConns is how many connections may be open, with or without a
// reader on them.
const maxAuditConns = 64

// serve answers on ln until ctx ends.
func (a *auditReader) serve(ctx context.Context, ln net.Listener) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = ln.Close() })()
	_ = a.srv.Serve(ctx, netutil.LimitListener(ln, maxAuditConns))
}
