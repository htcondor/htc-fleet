//go:build unix

// Command htc-collector-relay is a daemon that condor_master runs: the
// execution point's master and startd advertise to it, and it forwards
// their ads to the pool's collectors and writes how that goes to a state
// file. See internal/collectorrelay.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/htcondor/cedar/ccb"
	"github.com/htcondor/cedar/commands"
	"github.com/htcondor/cedar/security"
	cedarserver "github.com/htcondor/cedar/server"
	"github.com/htcondor/cedar/stream"
	htcondor "github.com/htcondor/golang-htcondor"
	"github.com/htcondor/golang-htcondor/config"
	"github.com/htcondor/golang-htcondor/daemon"

	"github.com/htcondor/htc-fleet/internal/collectorrelay"
	"github.com/htcondor/htc-fleet/internal/collectorrelay/relaystate"
)

// subsys is the relay's subsystem: its name in DAEMON_LIST, and the prefix
// of its settings.
const subsys = "COLLECTOR_RELAY"

// The relay's own settings are COLLECTOR_HOST, the collectors that it
// forwards to; with USE_OUTBOUND_CCB, OUTBOUND_CCB_ADDRESS, the brokers
// through which it reaches them; and relaystate.relaystate.StateFileKnob. Its
// connections to the collectors are encrypted, whatever
// SEC_CLIENT_ENCRYPTION says.

func main() {
	if err := runDaemon(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "htc-collector-relay:", err)
		os.Exit(1)
	}
}

// runDaemon runs the relay under condor_master until it is told to stop.
// args are those that condor_master passes: -local-name NAME and -sock ID
// count, -f and -t are ignored.
func runDaemon(args []string) error {
	localName, sock, err := parseArgs(args)
	if err != nil {
		return err
	}
	cfg, err := config.NewWithOptions(config.ConfigOptions{Subsystem: subsys, LocalName: localName})
	if err != nil {
		return fmt.Errorf("loading the configuration: %w", err)
	}
	// condor_master stops the relay fast, with SIGQUIT, when it stops the
	// startd fast; the startd's last invalidations need the Drain.
	// condor_master hands no shared-port endpoint to a daemon that it starts
	// as another user (COLLECTOR_RELAY_USERID); the relay binds it itself,
	// under the name in -sock, which HTC_MAC_RELAY_ADDRESS names.
	d, err := daemon.New(daemon.Options{Subsys: subsys, LocalName: localName, Sock: sock, Config: cfg,
		FastShutdownGrace: relayDrain + time.Second})
	if err != nil {
		return err
	}
	log := d.Slog()

	upstreams, brokers, err := targets(d.Config())
	if err != nil {
		return err
	}
	stateFile, _ := d.Config().Get(relaystate.StateFileKnob)
	if stateFile == "" {
		spool, _ := d.Config().Get("SPOOL")
		if spool == "" {
			return fmt.Errorf("neither %s nor SPOOL is set", relaystate.StateFileKnob)
		}
		stateFile = filepath.Join(spool, "collector_relay.json")
	}

	ln, err := d.Listener(func() (net.Listener, error) {
		return (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	})
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	if err := notSelf(upstreams, d.SharedPortName()); err != nil {
		return err
	}

	sec, err := d.ServerSecurityConfig(commands.UPDATE_STARTD_AD, "ADVERTISE_STARTD")
	if err != nil {
		return fmt.Errorf("building the security policy: %w", err)
	}
	srv := cedarserver.New(sec)
	if err := d.InstallSecurityLevels(srv); err != nil {
		return fmt.Errorf("building the security policy: %w", err)
	}
	az, err := d.NewAuthz(daemon.AuthzOptions{})
	if err != nil {
		return fmt.Errorf("building the authorization policy: %w", err)
	}
	srv.Authorizer = collectorrelay.LocalAdvertisers(az.Authorize)
	d.RegisterDefaultCommands(srv)

	// The relay advertises as this host's own daemons: with this host's
	// credentials.
	ctx := htcondor.WithDaemonCredential(context.Background(), "the collector relay forwards this host's ads")
	upstreamSessions := &sessions{lifetime: sessionLifetime}
	var dial atomic.Pointer[collectorrelay.DialConfig]
	dial.Store(&collectorrelay.DialConfig{
		Security: func(ctx context.Context, command int, address string) (*security.SecurityConfig, error) {
			sec, err := htcondor.GetSecurityConfigOrDefault(ctx, d.Config(), command, "CLIENT", address)
			if err == nil {
				sec.Encryption = security.SecurityRequired
				sec.SessionCache = upstreamSessions.get(time.Now())
			}
			return sec, err
		},
		Brokers: brokers,
		BrokerSecurity: func(ctx context.Context) (*security.SecurityConfig, error) {
			return htcondor.GetSecurityConfigOrDefault(ctx, d.Config(), ccb.CommandProxyConnect, "CLIENT", "")
		},
	})
	dialer := func(ctx context.Context, address string, command int) (*stream.Stream, error) {
		return dial.Load().Dial(ctx, address, command)
	}
	relay, err := collectorrelay.New(collectorrelay.Options{Upstreams: upstreams, Dial: dialer, StateFile: stateFile, Log: log,
		Linger: relayLinger, Drain: relayDrain})
	if err != nil {
		return err
	}
	relay.Register(srv)
	log.Info("collector relay starting", "collectors", upstreams, "brokers", brokers, "state_file", stateFile)

	// A reconfiguration may change the collectors and the brokers.
	var mu sync.Mutex
	d.OnReconfig(func(cfg *config.Config) {
		mu.Lock()
		defer mu.Unlock()
		u, b, err := targets(cfg)
		if err == nil {
			err = notSelf(u, d.SharedPortName())
		}
		if err != nil {
			log.Error("keeping the collectors and brokers as they were", "error", err)
			return
		}
		if slices.Equal(u, upstreams) && slices.Equal(b, brokers) {
			return
		}
		next := *dial.Load()
		next.Brokers = b
		dial.Store(&next)
		relay.SetUpstreams(u)
		upstreams, brokers = u, b
		log.Info("collectors changed", "collectors", u, "brokers", b)
	})

	serve := az.Serve(srv, log)
	return d.Serve(ctx, ln, func(ctx context.Context, ln net.Listener) error {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = relay.Run(ctx)
		}()
		// Daemons stopped with the relay send their last invalidations
		// after it is told to stop: it takes commands for Linger more.
		accept, stopAccept := context.WithCancel(context.WithoutCancel(ctx))
		defer stopAccept()
		stopLater := context.AfterFunc(ctx, func() { time.AfterFunc(relayLinger, stopAccept) })
		defer stopLater()
		err := serve(accept, ln)
		<-done
		if ctx.Err() != nil {
			return nil
		}
		return err
	})
}

// relayLinger and relayDrain are the Relay's Linger and Drain.
const (
	relayLinger = 2 * time.Second
	relayDrain  = 5 * time.Second
)

// notSelf refuses collectors that name this relay, at its shared-port id sock.
func notSelf(upstreams []string, sock string) error {
	if sock == "" {
		return nil
	}
	for _, u := range upstreams {
		if strings.Contains(u, "sock="+sock) && collectorrelay.OnThisHost(u) {
			return fmt.Errorf("COLLECTOR_HOST names this relay, %s", u)
		}
	}
	return nil
}

// sessionLifetime is how long the relay uses a security session with a
// collector. A collector that refuses a command on a session that it resumes
// does not say so; a new session's handshake does.
const sessionLifetime = 20 * time.Minute

// sessions is a cache of security sessions that is replaced by an empty one
// every lifetime.
type sessions struct {
	lifetime time.Duration

	mu    sync.Mutex
	cache *security.SessionCache
	made  time.Time
}

func (s *sessions) get(now time.Time) *security.SessionCache {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil || now.Sub(s.made) >= s.lifetime || now.Before(s.made) {
		s.cache, s.made = security.NewSessionCache(), now
	}
	return s.cache
}

// targets reads the collectors that the relay forwards to, and the brokers
// through which it reaches them, if any.
func targets(cfg *config.Config) (upstreams, brokers []string, err error) {
	collectors, _ := cfg.Get("COLLECTOR_HOST")
	if upstreams = collectorrelay.SplitAddresses(collectors); len(upstreams) == 0 {
		return nil, nil, errors.New("COLLECTOR_HOST names no collector")
	}
	if cfg.GetBool("USE_OUTBOUND_CCB", false) {
		brokerList, _ := cfg.Get("OUTBOUND_CCB_ADDRESS")
		if brokers = strings.Fields(brokerList); len(brokers) == 0 {
			return nil, nil, errors.New("USE_OUTBOUND_CCB is true, but OUTBOUND_CCB_ADDRESS names no broker")
		}
	}
	return upstreams, brokers, nil
}

// parseArgs returns the -local-name and -sock that condor_master passes, if any.
func parseArgs(args []string) (localName, sock string, err error) {
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		switch arg {
		case "-local-name", "-sock", "-p":
			if len(args) == 0 {
				return "", "", fmt.Errorf("%s needs a value", arg)
			}
			switch arg {
			case "-local-name":
				localName = args[0]
			case "-sock":
				sock = args[0]
			}
			args = args[1:]
		case "-f", "-t":
		default:
			return "", "", fmt.Errorf("unknown argument %q", arg)
		}
	}
	return localName, sock, nil
}
