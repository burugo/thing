// Package logging provides a level-filtered logger used internally by the
// thing ORM. External callers configure it via thing.SetLogger and
// thing.SetLogLevel.
package logging

import (
	"io"
	"log"
	"os"
	"sync"
)

// Level controls Thing library log verbosity.
type Level int

const (
	Default Level = iota
	Silent
	Error
	Warn
	Info
	Debug
)

// Logger is the minimal interface required for Thing logging.
type Logger interface {
	Printf(format string, args ...interface{})
}

var state = struct {
	sync.RWMutex
	logger Logger
	level  Level
}{
	logger: log.New(os.Stderr, "", log.LstdFlags),
	level:  Default,
}

func SetLogger(logger Logger) {
	state.Lock()
	defer state.Unlock()
	state.logger = logger
}

func SetOutput(w io.Writer) {
	if w == nil {
		SetLogger(nil)
		return
	}
	SetLogger(log.New(w, "", log.LstdFlags))
}

func SetLevel(level Level) {
	state.Lock()
	defer state.Unlock()
	state.level = level
}

func Debugf(format string, args ...interface{}) { logf(Debug, "DEBUG: "+format, args...) }
func Infof(format string, args ...interface{})  { logf(Info, "INFO: "+format, args...) }
func Warnf(format string, args ...interface{})  { logf(Warn, "WARN: "+format, args...) }
func Errorf(format string, args ...interface{}) { logf(Error, "ERROR: "+format, args...) }

func logf(level Level, format string, args ...interface{}) {
	state.RLock()
	logger := state.logger
	configuredLevel := state.level
	state.RUnlock()
	if logger == nil || !enabled(configuredLevel, level) {
		return
	}
	logger.Printf(format, args...)
}

func enabled(configuredLevel Level, messageLevel Level) bool {
	if configuredLevel == Default {
		configuredLevel = Warn
	}
	if configuredLevel == Silent {
		return false
	}
	return messageLevel <= configuredLevel
}
