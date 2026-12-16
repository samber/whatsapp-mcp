package wa

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"go.mau.fi/libsignal/logger"
	waLog "go.mau.fi/whatsmeow/util/log"
)

const (
	// hiddenLogLine replaces a whatsmeow or libsignal line above debug: those
	// lines can carry JIDs and phone numbers, which are never logged.
	hiddenLogLine = "whatsmeow log line (text hidden above debug)"
	// logModuleKey names the whatsmeow module or libsignal caller of a line.
	logModuleKey = "module"
	// libsignalModule is the module name of libsignal's lines.
	libsignalModule = "libsignal"
)

// waLogger adapts whatsmeow's logger to slog. Above debug it logs only the
// module and level with a fixed message, since whatsmeow lines can carry JIDs.
// At debug it passes whatsmeow's lines through verbatim, JIDs and phone
// numbers included: debug level writes personal data to the logs (serve warns
// at startup), so it is for local troubleshooting only.
type waLogger struct {
	log    *slog.Logger
	module string
}

var _ waLog.Logger = waLogger{}

func newWALogger(log *slog.Logger, module string) waLogger {
	return waLogger{log: log, module: module}
}

func (l waLogger) line(level slog.Level, msg string, args []any) {
	ctx := context.Background()
	if !l.log.Enabled(ctx, level) {
		return
	}

	if level <= slog.LevelDebug {
		l.log.Log(ctx, level, fmt.Sprintf(msg, args...), slog.String(logModuleKey, l.module))
		return
	}

	l.log.Log(ctx, level, hiddenLogLine, slog.String(logModuleKey, l.module))
}

// Debugf forwards the formatted line at debug.
func (l waLogger) Debugf(msg string, args ...any) { l.line(slog.LevelDebug, msg, args) }

// Infof logs the module only.
func (l waLogger) Infof(msg string, args ...any) { l.line(slog.LevelInfo, msg, args) }

// Warnf logs the module only.
func (l waLogger) Warnf(msg string, args ...any) { l.line(slog.LevelWarn, msg, args) }

// Errorf logs the module only.
func (l waLogger) Errorf(msg string, args ...any) { l.line(slog.LevelError, msg, args) }

// Sub returns the logger of a sub-module.
func (l waLogger) Sub(module string) waLog.Logger {
	return waLogger{log: l.log, module: l.module + "/" + module}
}

// signalLogger adapts libsignal's global logger like waLogger: its default
// logger prints every line, peer addresses included, to stdout.
type signalLogger struct{ log *slog.Logger }

var _ logger.Loggable = signalLogger{}

func (l signalLogger) line(level slog.Level, caller, msg string) {
	ctx := context.Background()
	if !l.log.Enabled(ctx, level) {
		return
	}

	if level <= slog.LevelDebug {
		l.log.Log(ctx, level, msg, slog.String(logModuleKey, libsignalModule), slog.String("caller", caller))
		return
	}

	l.log.Log(ctx, level, hiddenLogLine, slog.String(logModuleKey, libsignalModule))
}

// Debug forwards the line at debug.
func (l signalLogger) Debug(caller, msg string) { l.line(slog.LevelDebug, caller, msg) }

// Info logs the module only.
func (l signalLogger) Info(caller, msg string) { l.line(slog.LevelInfo, caller, msg) }

// Warning logs the module only.
func (l signalLogger) Warning(caller, msg string) { l.line(slog.LevelWarn, caller, msg) }

// Error logs the module only.
func (l signalLogger) Error(caller, msg string) { l.line(slog.LevelError, caller, msg) }

// Configure is a no-op: the slog level filters lines.
func (signalLogger) Configure(string) {}

var signalLoggerOnce sync.Once

// setupSignalLogger installs signalLogger as libsignal's global logger, once
// per process. libsignal otherwise sets its default logger lazily, without a
// lock, on the first key signature: two first pairings at once race on it.
// The first caller's logger wins.
func setupSignalLogger(log *slog.Logger) {
	signalLoggerOnce.Do(func() {
		var l logger.Loggable = signalLogger{log: log}
		logger.Setup(&l)
	})
}

// SetupSignalLogger installs libsignal's global logger once per process, the
// same way OpenContainer and NewManager do. A test binary calls it before any
// goroutine creates a device, so the lazy default initialisation never races
// with the install.
func SetupSignalLogger(log *slog.Logger) { setupSignalLogger(log) }
