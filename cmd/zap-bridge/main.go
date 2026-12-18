// Command zap-bridge links a dedicated WhatsApp number, stores the messages of the
// groups it serves and calls an Orca bot webhook when someone asks for it.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mdp/qrterminal/v4"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/v1cferr/zap-bridge/internal/bridge"
	"github.com/v1cferr/zap-bridge/internal/config"
	"github.com/v1cferr/zap-bridge/internal/store"
	"github.com/v1cferr/zap-bridge/internal/wa"
)

// exitRelink is the exit status when the session is gone and a human must run
// `zap-bridge login` again. The systemd unit does not restart on it.
const exitRelink = 3

var errRelink = errors.New("no active WhatsApp session (never linked, logged out or replaced); run `zap-bridge login`")

const usage = `zap-bridge: WhatsApp group bridge for an Orca bot

Usage:
  zap-bridge login  [flags]   link this device by scanning a QR code
  zap-bridge join   [flags] <link-or-code>...
                              join groups through invite links (or bare codes)
  zap-bridge groups [flags]   list the groups the bot is in, with their JIDs
  zap-bridge run    [flags]   run the bridge

Flags:
`

type options struct {
	configPath string
	logLevel   string
}

func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help" {
		fmt.Fprint(os.Stderr, usage)
		newFlags(&options{}).PrintDefaults()
		os.Exit(2)
	}
	cmd := os.Args[1]
	var opts options
	fs := newFlags(&opts)
	_ = fs.Parse(os.Args[2:])

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "login":
		err = runLogin(ctx, opts)
	case "groups":
		err = runGroups(ctx, opts)
	case "join":
		err = runJoin(ctx, opts, fs.Args())
	case "run":
		err = runBridge(ctx, opts)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		fs.PrintDefaults()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "zap-bridge:", err)
		if errors.Is(err, errRelink) {
			os.Exit(exitRelink)
		}
		os.Exit(1)
	}
}

func newFlags(o *options) *flag.FlagSet {
	fs := flag.NewFlagSet("zap-bridge", flag.ExitOnError)
	fs.StringVar(&o.configPath, "config", config.DefaultPath(), "path to config.toml")
	fs.StringVar(&o.logLevel, "log-level", "INFO", "whatsmeow log level: DEBUG, INFO, WARN or ERROR")
	return fs
}

// session is an open WhatsApp session for a one-shot command.
type session struct {
	cfg       *config.Config
	cli       *whatsmeow.Client
	container *sqlstore.Container
	settler   *wa.Settler
}

// openSession loads the config and opens the WhatsApp session. The settler is
// registered before anything connects, so it sees every event.
func openSession(ctx context.Context, opts options) (*session, error) {
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return nil, err
	}
	cli, container, err := wa.Open(ctx, cfg.StateDir, opts.logLevel)
	if err != nil {
		return nil, err
	}
	s := &session{cfg: cfg, cli: cli, container: container, settler: wa.NewSettler()}
	cli.AddEventHandler(s.settler.Observe)
	return s, nil
}

// close shuts the session down in order: let background sync finish (at most
// settleMax), disconnect, give in-flight handlers a moment to return, and only then
// close the database they write to.
func (s *session) close(ctx context.Context, settleMax time.Duration) {
	if s.cli.IsConnected() && settleMax > 0 {
		s.settler.Wait(ctx, settleQuiet, settleMax)
	}
	s.cli.Disconnect()
	time.Sleep(500 * time.Millisecond)
	_ = s.container.Close()
}

// How long one-shot commands wait for background sync before disconnecting.
const (
	settleQuiet    = 3 * time.Second
	settleMax      = 20 * time.Second
	loginSettleMax = 60 * time.Second
)

func runLogin(ctx context.Context, opts options) error {
	sess, err := openSession(ctx, opts)
	if err != nil {
		return err
	}
	settle := time.Duration(0)
	defer func() { sess.close(ctx, settle) }()
	cfg, cli := sess.cfg, sess.cli
	if cli.Store.ID != nil {
		fmt.Printf("Already linked as %s. Unlink the device in WhatsApp and delete %s to start over.\n",
			cli.Store.ID.ToNonAD(), filepath.Join(cfg.StateDir, wa.SessionDBName))
		return nil
	}
	connected := make(chan struct{}, 1)
	cli.AddEventHandler(func(evt any) {
		if _, ok := evt.(*events.Connected); ok {
			select {
			case connected <- struct{}{}:
			default:
			}
		}
	})
	qrChan, err := cli.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := cli.Connect(); err != nil {
		return err
	}
	fmt.Println("On the bot's phone: WhatsApp > Settings > Linked devices > Link a device, then scan:")
	for item := range qrChan {
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			fmt.Println()
			qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, os.Stdout)
			fmt.Printf("(code refreshes in %s)\n", item.Timeout.Round(time.Second))
		case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
			fmt.Println("WhatsApp asked for a passkey confirmation; confirm it on the phone.")
		case whatsmeow.QRChannelSuccess.Event:
			fmt.Printf("Linked as %s. Waiting for the first sync...\n", cli.Store.ID.ToNonAD())
			select {
			case <-connected:
			case <-time.After(30 * time.Second):
			case <-ctx.Done():
			}
			// The first sync (contacts, app state) runs now; let it finish so the
			// next command starts from a complete session.
			settle = loginSettleMax
			fmt.Println("Done. Next: `zap-bridge groups` to find the group JIDs for config.toml.")
			return nil
		case whatsmeow.QRChannelEventError:
			return fmt.Errorf("pairing failed: %w", item.Error)
		default:
			return fmt.Errorf("pairing failed: %s", item.Event)
		}
	}
	return ctx.Err()
}

// connectAndWait connects and blocks until the socket is ready.
func connectAndWait(ctx context.Context, cli *whatsmeow.Client) error {
	if cli.Store.ID == nil {
		return errors.New("not linked yet; run `zap-bridge login` first")
	}
	ready := make(chan struct{}, 1)
	cli.AddEventHandler(func(evt any) {
		if _, ok := evt.(*events.Connected); ok {
			select {
			case ready <- struct{}{}:
			default:
			}
		}
	})
	if err := cli.Connect(); err != nil {
		return err
	}
	select {
	case <-ready:
		return nil
	case <-time.After(60 * time.Second):
		return errors.New("timed out waiting for the WhatsApp connection")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func runGroups(ctx context.Context, opts options) error {
	sess, err := openSession(ctx, opts)
	if err != nil {
		return err
	}
	defer sess.close(ctx, settleMax)
	cfg, cli := sess.cfg, sess.cli
	policy, err := newPolicy(cfg, nil)
	if err != nil {
		return err
	}
	if err := connectAndWait(ctx, cli); err != nil {
		return err
	}
	groups, err := cli.GetJoinedGroups(ctx)
	if err != nil {
		return err
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	owner := policy.ExpandOwner(ctx, wa.NewClient(cli))
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "JID\tNAME\tMEMBERS\tACTIVE (%s)\n", cfg.GroupPolicy)
	for _, g := range groups {
		status := policy.Classify(g.JID, g.Participants, owner)
		mark := "no"
		switch {
		case status.Active():
			mark = "ACTIVE"
		case status.OwnerOnly():
			mark = "OWNER ONLY"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s: %s\n", g.JID, g.Name, len(g.Participants), mark, status)
	}
	return tw.Flush()
}

// joinDelay spaces out joins so the account stays low-volume.
const joinDelay = 5 * time.Second

func runJoin(ctx context.Context, opts options, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: zap-bridge join <invite-link-or-code> [more...]")
	}
	sess, err := openSession(ctx, opts)
	if err != nil {
		return err
	}
	defer sess.close(ctx, settleMax)
	if err := connectAndWait(ctx, sess.cli); err != nil {
		return err
	}
	if failed := wa.Join(ctx, sess.cli, args, joinDelay, os.Stdout); failed > 0 {
		return fmt.Errorf("%d of %d invite links failed", failed, len(args))
	}
	fmt.Fprintln(os.Stderr, "Next: `zap-bridge groups` to see which groups are active.")
	return nil
}

func runBridge(ctx context.Context, opts options) error {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg, err := config.Load(opts.configPath)
	if err != nil {
		return err
	}
	if err := cfg.ValidateForRun(); err != nil {
		return err
	}
	senders, err := bridge.ParseJIDSet(cfg.AllowedSenders)
	if err != nil {
		return fmt.Errorf("config allowed_senders: %w", err)
	}
	dmTargets, err := bridge.ParseJIDSet(cfg.DMTargets)
	if err != nil {
		return fmt.Errorf("config dm_targets: %w", err)
	}
	if len(dmTargets) > 0 {
		logger.Info("serving direct messages of dm_targets (stored, /send, prefix trigger)", "dm_targets", len(dmTargets))
	}
	if len(senders) == 0 && cfg.SenderPolicy == config.SenderPolicyAllowlist {
		logger.Warn("allowed_senders is empty: messages are stored but nobody can call the bot")
	}

	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.StateDir, "messages.db"))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	rawCli, container, err := wa.Open(ctx, cfg.StateDir, opts.logLevel)
	if err != nil {
		return err
	}
	defer func() { _ = container.Close() }()
	if rawCli.Store.ID == nil {
		return errRelink
	}
	cli := wa.NewClient(rawCli)
	policy, err := newPolicy(cfg, logger)
	if err != nil {
		return err
	}
	policy.WA = cli
	if policy.Mode == bridge.ModeOwnerAdmin {
		logger.Warn("group_policy owner_admin: every group where the owner is an admin is stored and served")
		if policy.OwnerMemberGroups {
			logger.Warn("owner_member_groups: every group where the owner is a member is stored; only the owner may call the bot there")
		}
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	b := &bridge.Bridge{
		WA: cli, Policy: policy, Store: st, Senders: senders, DMTargets: dmTargets, Prefix: cfg.Prefix,
		Notifier: bridge.NewWebhook(cfg.WebhookURL, logger), Log: logger,
		RefusalText: cfg.RefusalText, OwnerOnlyRefusalText: cfg.OwnerOnlyRefusal(), NoReplyTrigger: !cfg.ReplyTriggerEnabled(),
		SenderPolicy: cfg.SenderPolicy, MonthlyQuota: cfg.MonthlyQuota, QuotaText: cfg.QuotaText,
		Media: &bridge.Media{
			Store: st, DL: cli, Dir: filepath.Join(cfg.StateDir, "media"),
			MaxBytes: cfg.MediaMaxBytes(), Stickers: cfg.StickersEnabled(),
			Interval: bridge.DefaultDownloadInterval, ImportRoot: cfg.ImportRoot, Log: logger,
		},
		Processor: &bridge.Processor{
			Store: st, Exec: bridge.OSExec{}, WhisperModel: cfg.WhisperModel,
			Language: cfg.TranscribeLanguage, Frames: cfg.VideoFrames, Log: logger,
		},
	}
	if cfg.ReplyWatchdogTimeout > 0 {
		b.Watchdog = &bridge.Watchdog{Timeout: cfg.ReplyWatchdogTimeout, Text: cfg.WatchdogText}
		logger.Info("reply watchdog on", "timeout", cfg.ReplyWatchdogTimeout.String())
	}
	if cfg.SenderPolicy == config.SenderPolicyMembers {
		if len(policy.Owner) == 0 {
			logger.Warn("sender_policy members without owner: every caller outside allowed_senders has a quota")
		}
		if cfg.NtfyTopicFile != "" {
			b.Ntfy = &bridge.Ntfy{
				Server: cfg.NtfyServer, TopicFile: cfg.NtfyTopicFile,
				Client: &http.Client{Timeout: bridge.NtfyTimeout},
			}
		} else {
			logger.Info("ntfy_topic_file is not set: calls are not notified")
		}
		logger.Info("sender_policy members: any member of an active group can call the bot",
			"monthly_quota", cfg.MonthlyQuota)
	}
	if cfg.WhisperModel == "" {
		logger.Info("whisper_model is not set: audio and video get no transcripts")
	}
	b.Start(ctx)
	cli.AddEventHandler(func(evt any) {
		switch e := evt.(type) {
		case *events.Connected:
			logger.Info("whatsapp connected", "as", cli.Store.ID.ToNonAD().String())
			b.HandleEvent(evt)
		case *events.Disconnected:
			logger.Warn("whatsapp disconnected; whatsmeow will reconnect with backoff")
		case *events.LoggedOut:
			logger.Error("whatsapp logged this device out", "reason", e.Reason.String())
			cancel(errRelink)
		case *events.StreamReplaced:
			// Another client took over this session. Reconnecting would fight it.
			logger.Error("whatsapp session opened elsewhere (stream replaced)")
			cancel(errRelink)
		case *events.TemporaryBan:
			logger.Error("whatsapp temporary ban", "detail", e.String())
		case *events.GroupInfo:
			if e.Name != nil {
				cli.ForgetGroupName(e.JID)
			}
			b.HandleEvent(evt)
		default:
			b.HandleEvent(evt)
		}
	})

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: b.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cancel(fmt.Errorf("http server: %w", err))
		}
	}()
	logger.Info("http api listening", "addr", ln.Addr().String())

	// Connect once; from here on whatsmeow owns reconnection (see wa.Open).
	if err := cli.Connect(); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	<-ctx.Done()

	logger.Info("shutting down")
	shutdownCtx, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	_ = srv.Shutdown(shutdownCtx)
	cli.Disconnect()
	b.Wait()

	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}

// newPolicy builds the group policy from the config. The caller sets WA when the
// policy has to look groups up.
func newPolicy(cfg *config.Config, logger *slog.Logger) (*bridge.Policy, error) {
	allow, err := bridge.ParseJIDSet(cfg.AllowedGroups)
	if err != nil {
		return nil, fmt.Errorf("config allowed_groups: %w", err)
	}
	owner, err := bridge.ParseJIDSet(cfg.Owner)
	if err != nil {
		return nil, fmt.Errorf("config owner: %w", err)
	}
	return &bridge.Policy{
		Mode: cfg.GroupPolicy, Allow: allow, Owner: owner, OwnerMemberGroups: cfg.OwnerMemberGroups, Log: logger,
	}, nil
}
