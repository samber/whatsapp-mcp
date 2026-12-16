// Command whatsapp-mcp is a remote MCP server exposing the user's WhatsApp account.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/samber/whatsapp-mcp/internal/config"
	"github.com/samber/whatsapp-mcp/internal/crypto"
	"github.com/samber/whatsapp-mcp/internal/logerr"
	"github.com/samber/whatsapp-mcp/internal/store"
	"github.com/samber/whatsapp-mcp/internal/wa"
)

const (
	cmdGenkey  = "genkey"
	cmdVersion = "version"

	// exitFailure is the conventional non-zero exit code for any error.
	exitFailure = 1
	// reasonCLI is the "user disconnected" log reason for the disconnect command.
	reasonCLI = "cli"
)

// allCommands lists every subcommand, for the unknown-command message.
var allCommands = []string{config.CmdServe, cmdGenkey, config.CmdRekey, config.CmdDisconnect, cmdVersion}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

// run dispatches the subcommand and returns the process exit code. A missing
// subcommand, or one starting with "-", means serve with those flags.
func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cmd := config.CmdServe
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}

	switch cmd {
	case cmdVersion:
		return runVersion(stdout)
	case cmdGenkey:
		return runGenkey(cmd, args, stdout, stderr)
	case config.CmdServe, config.CmdDisconnect, config.CmdRekey:
		return runConfigured(cmd, args, getenv, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q (want %s)\n", cmd, strings.Join(allCommands, ", "))

		return exitFailure
	}
}

// runVersion prints the build version.
func runVersion(stdout io.Writer) int {
	if _, err := fmt.Fprintln(stdout, appVersion()); err != nil {
		return exitFailure
	}

	return 0
}

// runGenkey prints a fresh keyring entry. It never loads config: it creates
// the key the config needs.
func runGenkey(cmd string, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		_, _ = fmt.Fprintf(stderr, "%s: unexpected arguments %q\n", cmd, args)
		return exitFailure
	}

	entry, err := crypto.GenerateKey()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitFailure
	}

	if _, err := fmt.Fprintln(stdout, entry); err != nil {
		return exitFailure
	}

	return 0
}

// runConfigured loads the configuration of a command that needs one, then runs it.
func runConfigured(cmd string, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cfg, err := config.Load(cmd, args, getenv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			config.Usage(stdout)
			return 0
		}

		_, _ = fmt.Fprintln(stderr, err)

		return exitFailure
	}

	switch cmd {
	case config.CmdDisconnect:
		err = runDisconnect(context.Background(), cfg, stdout)
	case config.CmdRekey:
		err = runRekey(context.Background(), cfg, stdout)
	default:
		ctx, stop := signalContext(context.Background())
		err = runServe(ctx, cfg, stdout)

		stop()
	}

	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return exitFailure
	}

	return 0
}

// openStore parses the keyring and opens the database named by cfg.
func openStore(ctx context.Context, cfg config.Config) (*store.Store, error) {
	kr, err := crypto.ParseKeyring(cfg.EncryptionKeys)
	if err != nil {
		return nil, err
	}

	return store.Open(ctx, cfg.DBPath, kr)
}

// runDisconnect deletes a user, found by user id, account JID or E.164
// number, with every token stored for them and their whatsmeow device rows,
// and logs the linked device out of the account by connecting it.
//
// The command runs beside the server, which owns the live sessions. When the
// logout connects, WhatsApp replaces the server's stream and the server drops
// that session and its buffer. When the logout fails before connecting, the
// server keeps the live session and its in-memory buffer for the deleted user
// until its idle sweep ends it; nothing of it is on disk any more.
func runDisconnect(ctx context.Context, cfg config.Config, stdout io.Writer) (err error) {
	st, err := openStore(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, st.Close()) }()

	kr, err := crypto.ParseKeyring(cfg.EncryptionKeys)
	if err != nil {
		return err
	}

	logout := func(ctx context.Context, deviceJID string) error {
		return wa.LogoutDevice(ctx, st, kr, slog.Default(), deviceJID)
	}

	return disconnectUser(ctx, st, cfg.Args[0], stdout, logout)
}

// deviceLogout logs a device out of the WhatsApp account; nil (nullable)
// skips the logout.
type deviceLogout func(ctx context.Context, deviceJID string) error

// msgPhoneMayListDevice tells the operator a logout failed; it names no
// number or JID.
const msgPhoneMayListDevice = "the device could not be logged out: the phone may still list it under Linked devices, where the user can remove it\n"

// msgAlreadyUnlinked tells the operator the phone had already removed the
// device; it names no number or JID.
const msgAlreadyUnlinked = "the device was already unlinked on the phone\n"

// disconnectUser deletes the user and their tokens, logs their device out of
// the account while its rows still exist, then deletes the device rows. A
// failed logout deletes everything all the same and prints a warning. The
// output names the internal user id only: the argument is a phone number or
// JID, which is never echoed or logged.
func disconnectUser(ctx context.Context, st *store.Store, who string, stdout io.Writer, logout deviceLogout) error {
	u, err := st.UserByJIDOrID(ctx, who)
	if err != nil {
		return fmt.Errorf("disconnect: %w", err)
	}

	// The user row (tokens and anchors) goes first, then the whatsmeow device
	// it named, which lives on another connection and cannot join that
	// transaction. A failed device delete is left to the orphan sweep.
	deviceJID, err := st.DeleteUser(ctx, u.ID)
	if err != nil {
		return fmt.Errorf("disconnect: %w", err)
	}

	var note string

	if logout != nil && deviceJID != "" {
		switch err := logout(ctx, deviceJID); {
		case err == nil:
		case errors.Is(err, wa.ErrDeviceAlreadyUnlinked):
			note = msgAlreadyUnlinked
		default:
			note = msgPhoneMayListDevice

			slog.WarnContext(ctx, "disconnect: device logout failed", slog.String("user_id", u.ID), slog.String("error_type", logerr.Type(err)))
		}
	}

	if err := st.DeleteDevice(ctx, deviceJID); err != nil {
		slog.WarnContext(ctx, "disconnect: device delete failed, left to the orphan sweep",
			slog.String("user_id", u.ID), slog.String("error_type", logerr.Type(err)))
	}

	slog.InfoContext(ctx, "user disconnected", slog.String("user_id", u.ID), slog.String("reason", reasonCLI))

	if _, err := fmt.Fprintf(stdout, "disconnected user %s\n", u.ID); err != nil {
		return err
	}

	if note != "" {
		_, err = io.WriteString(stdout, note)
	}

	return err
}
