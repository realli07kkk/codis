package log

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/rs/zerolog"
	"gopkg.in/natefinch/lumberjack.v2"
)

// logger is swapped by Init, which tests (and any future reload) can call while
// other goroutines are still logging, so it is published atomically instead of
// being written under the readers' feet.
var logger atomic.Pointer[zerolog.Logger]

// nopLogger backs the (very short) window before Init installs the real one.
var nopLogger = zerolog.Nop()

// loadedLogger returns the logger installed by Init. The atomic load makes
// logger reads race-free even if Init is called again concurrently.
func loadedLogger() *zerolog.Logger {
	if l := logger.Load(); l != nil {
		return l
	}
	return &nopLogger
}

func Init(level string, file string, dir string, rotation bool, size int, age int, backups int, compress bool) {
	// log level
	switch level {
	case "debug":
		zerolog.SetGlobalLevel(zerolog.DebugLevel)
	case "info":
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
	case "warn":
		zerolog.SetGlobalLevel(zerolog.WarnLevel)
	default:
		panic(fmt.Sprintf("unknown log level: %s", level))
	}

	// dir
	dir, err := filepath.Abs(dir)
	if err != nil {
		panic(fmt.Sprintf("failed to determine current directory: %v", err))
	}
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		err = os.MkdirAll(dir, 0777)
		if err != nil {
			panic(fmt.Sprintf("mkdir failed. dir=[%s], error=[%v]", dir, err))
		}
	}
	path := filepath.Join(dir, file)

	// log file
	consoleWriter := zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: "2006-01-02 15:04:05"}
	var fileWriter io.Writer
	if rotation {
		// 即便告警级别没有输出，也让 Dashboard 能区分任务日志与控制台。
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			panic(fmt.Sprintf("open log file failed: %v", err))
		}
		_ = f.Close()
		fileWriter = &lumberjack.Logger{
			Filename:   path,
			MaxSize:    size, // megabytes
			MaxBackups: backups,
			MaxAge:     age,      //days
			Compress:   compress, // disabled by default
			LocalTime:  true,
		}
	} else {
		fileWriter, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0666)
	}
	if err != nil {
		panic(fmt.Sprintf("open log file failed. file=[%s], err=[%s]", path, err))
	}
	multi := zerolog.MultiLevelWriter(consoleWriter, fileWriter)
	l := zerolog.New(multi).With().Timestamp().Logger()
	logger.Store(&l)
	Infof("log_level: [%v], log_file: [%v]", level, path)
}
