package log

import (
	"fmt"
	"os"
	"strings"

	"github.com/go-stack/stack"
	"github.com/rs/zerolog"
)

// IsDebugEnabled reports whether debug-level messages will actually be
// emitted. zerolog formats (and therefore allocates) a Debugf message before
// its own level check discards it, so hot paths must test this first and skip
// the whole call — including any expensive argument such as e.String().
//
// It reads zerolog's atomic global level, so it allocates nothing and is safe
// to call concurrently with a level change (e.g. log.Init at startup).
func IsDebugEnabled() bool {
	return zerolog.GlobalLevel() <= zerolog.DebugLevel
}

func Debugf(format string, args ...interface{}) {
	loadedLogger().Debug().Msgf(format, args...)
}

func Infof(format string, args ...interface{}) {
	loadedLogger().Info().Msgf(format, args...)
}

func Warnf(format string, args ...interface{}) {
	loadedLogger().Warn().Msgf(format, args...)
}

// Panicf logs the message with a stack trace and exits the process. Upstream
// RedisShake relies on this as its fatal-error path; codis-shake runs one
// migration per process and reports the exit code to codis-dashboard, so the
// behaviour is kept unchanged. The stack frame prefixes are adjusted to the
// vendored import path and the codis-shake entry point.
func Panicf(format string, args ...interface{}) {
	frames := stack.Trace()
	errMsg := fmt.Sprintf(format, args...)
	for _, frame := range frames {
		frameStr := fmt.Sprintf("%+v", frame)
		if strings.HasPrefix(frameStr, "github.com/CodisLabs/codis/cmd/shake/main.go") {
			frameStr = "codis/cmd/" + frameStr
		}
		if strings.HasPrefix(frameStr, "github.com/CodisLabs/codis/pkg/shake/log/func") {
			continue
		}
		errMsg += fmt.Sprintf("\n\t\t\t%v -> %n()", frameStr, frame)
	}
	loadedLogger().Error().Msg(errMsg)
	os.Exit(1)
}
