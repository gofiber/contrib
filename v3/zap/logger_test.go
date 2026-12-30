package zap

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3/log"
	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// testEncoderConfig encoder config for testing, copy from zap
func testEncoderConfig() zapcore.EncoderConfig {
	return zapcore.EncoderConfig{
		MessageKey:     "msg",
		LevelKey:       "level",
		NameKey:        "name",
		TimeKey:        "ts",
		CallerKey:      "caller",
		FunctionKey:    "func",
		StacktraceKey:  "stacktrace",
		LineEnding:     "\n",
		EncodeTime:     zapcore.EpochTimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}
}

// humanEncoderConfig copy from zap
func humanEncoderConfig() zapcore.EncoderConfig {
	cfg := testEncoderConfig()
	cfg.EncodeTime = zapcore.ISO8601TimeEncoder
	cfg.EncodeLevel = zapcore.CapitalLevelEncoder
	cfg.EncodeDuration = zapcore.StringDurationEncoder
	return cfg
}

func getWriteSyncer(file string) zapcore.WriteSyncer {
	_, err := os.Stat(file)
	if os.IsNotExist(err) {
		_ = os.MkdirAll(filepath.Dir(file), 0o744)
	}

	f, _ := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)

	return zapcore.AddSync(f)
}

// TestCoreOption test zapcore config option
func TestCoreOption(t *testing.T) {
	buf := new(bytes.Buffer)

	dynamicLevel := zap.NewAtomicLevel()

	dynamicLevel.SetLevel(zap.InfoLevel)

	logger := NewLogger(
		LoggerConfig{
			CoreConfigs: []CoreConfig{
				{
					Encoder:      zapcore.NewConsoleEncoder(humanEncoderConfig()),
					WriteSyncer:  zapcore.AddSync(os.Stdout),
					LevelEncoder: dynamicLevel,
				},
				{
					Encoder:      zapcore.NewJSONEncoder(humanEncoderConfig()),
					WriteSyncer:  getWriteSyncer("./all/log.log"),
					LevelEncoder: zap.NewAtomicLevelAt(zapcore.DebugLevel),
				},
				{
					Encoder:     zapcore.NewJSONEncoder(humanEncoderConfig()),
					WriteSyncer: getWriteSyncer("./debug/log.log"),
					LevelEncoder: zap.LevelEnablerFunc(func(lev zapcore.Level) bool {
						return lev == zap.DebugLevel
					}),
				},
				{
					Encoder:     zapcore.NewJSONEncoder(humanEncoderConfig()),
					WriteSyncer: getWriteSyncer("./info/log.log"),
					LevelEncoder: zap.LevelEnablerFunc(func(lev zapcore.Level) bool {
						return lev == zap.InfoLevel
					}),
				},
				{
					Encoder:     zapcore.NewJSONEncoder(humanEncoderConfig()),
					WriteSyncer: getWriteSyncer("./warn/log.log"),
					LevelEncoder: zap.LevelEnablerFunc(func(lev zapcore.Level) bool {
						return lev == zap.WarnLevel
					}),
				},
				{
					Encoder:     zapcore.NewJSONEncoder(humanEncoderConfig()),
					WriteSyncer: getWriteSyncer("./error/log.log"),
					LevelEncoder: zap.LevelEnablerFunc(func(lev zapcore.Level) bool {
						return lev >= zap.ErrorLevel
					}),
				},
			},
		})
	defer logger.Sync()

	logger.SetOutput(buf)

	logger.Debug("this is a debug log")
	// test log level
	assert.False(t, strings.Contains(buf.String(), "this is a debug log"))

	logger.Error("this is a warn log")
	// test log level
	assert.True(t, strings.Contains(buf.String(), "this is a warn log"))
	// test console encoder result
	assert.True(t, strings.Contains(buf.String(), "\tERROR\t"))

	logger.SetLevel(log.LevelDebug)
	logger.Debug("this is a debug log")
	assert.True(t, strings.Contains(buf.String(), "this is a debug log"))
}

func TestCoreConfigs(t *testing.T) {
	buf := new(bytes.Buffer)

	logger := NewLogger(LoggerConfig{
		CoreConfigs: []CoreConfig{
			{
				Encoder:      zapcore.NewConsoleEncoder(humanEncoderConfig()),
				LevelEncoder: zap.NewAtomicLevelAt(zap.WarnLevel),
				WriteSyncer:  zapcore.AddSync(buf),
			},
		},
	})
	defer logger.Sync()
	// output to buffer
	logger.SetOutput(buf)

	logger.Infof("this is a info log %s", "msg")
	assert.False(t, strings.Contains(buf.String(), "this is a info log"))
	logger.Warnf("this is a warn log %s", "msg")
	assert.True(t, strings.Contains(buf.String(), "this is a warn log"))
}

// TestCoreOptions test zapcore config option
func TestZapOptions(t *testing.T) {
	buf := new(bytes.Buffer)

	logger := NewLogger(
		LoggerConfig{
			ZapOptions: []zap.Option{
				zap.AddCaller(),
			},
		},
	)
	defer logger.Sync()

	logger.SetOutput(buf)

	logger.Debug("this is a debug log")
	assert.False(t, strings.Contains(buf.String(), "this is a debug log"))

	logger.Error("this is a warn log")
	// test caller in log result
	assert.True(t, strings.Contains(buf.String(), "caller"))
}

func TestPanicLevel(t *testing.T) {
	buf := new(bytes.Buffer)
	logger := NewLogger()
	defer func() {
		_ = logger.Sync()
	}()
	logger.SetOutput(buf)
	log.SetLogger[*zap.Logger](logger)

	for name, logPanic := range map[string]func(){
		"Panic":  func() { log.Panic("no database") },
		"Panicf": func() { log.Panicf("no %s", "database") },
		"Panicw": func() { log.Panicw("no database", "host", "db1") },
	} {
		t.Run(name, func(t *testing.T) {
			buf.Reset()
			assert.PanicsWithValue(t, "no database", logPanic)

			var entry map[string]any
			assert.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
			assert.Equal(t, "panic", entry["level"])
			assert.Equal(t, "no database", entry["msg"])
		})
	}
}

func TestLogwWithoutPairs(t *testing.T) {
	buf := new(bytes.Buffer)
	logger := NewLogger(LoggerConfig{
		ZapOptions: []zap.Option{zap.WithFatalHook(zapcore.WriteThenPanic)}, // instead of an exit
	})
	defer func() {
		_ = logger.Sync()
	}()
	logger.SetOutput(buf)

	for _, tc := range []struct {
		name    string
		level   string
		logw    func(msg string, keyvals ...any)
		aborts  bool
		keyvals []any
	}{
		{name: "info, no pair", level: "info", logw: logger.Infow},
		{name: "info, odd", level: "info", logw: logger.Infow, keyvals: []any{"host", "db1", "port"}},
		{name: "panic, no pair", level: "panic", logw: logger.Panicw, aborts: true},
		{name: "panic, odd", level: "panic", logw: logger.Panicw, aborts: true, keyvals: []any{"port"}},
		{name: "fatal, no pair", level: "fatal", logw: logger.Fatalw, aborts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf.Reset()
			logw := func() { tc.logw("no database", tc.keyvals...) }
			if tc.aborts {
				assert.Panics(t, logw)
			} else {
				logw()
			}

			var entry map[string]any
			assert.NoError(t, json.Unmarshal(buf.Bytes(), &entry))
			assert.Equal(t, tc.level, entry["level"])
			assert.Equal(t, "no database", entry["msg"])
			if len(tc.keyvals) > 0 {
				assert.Equal(t, "KEYVALS UNPAIRED", entry["port"])
			}
		})
	}
}

func TestWithContextCaller(t *testing.T) {
	buf := new(bytes.Buffer)
	logger := NewLogger(LoggerConfig{
		ZapOptions: []zap.Option{
			zap.AddCaller(),
			zap.AddCallerSkip(3),
		},
	})
	logger.SetOutput(buf)

	logger.WithContext(context.Background()).Info("Hello, World!")
	var logStructMap map[string]interface{}
	err := json.Unmarshal(buf.Bytes(), &logStructMap)
	assert.Nil(t, err)
	value := logStructMap["caller"]
	caller, ok := value.(string)
	assert.True(t, ok)
	assert.Regexp(t, regexp.MustCompile(`zap/logger_test.go:\d+`), caller)
}

// TestWithExtraKeys test WithExtraKeys option
func TestWithExtraKeys(t *testing.T) {
	buf := new(bytes.Buffer)
	logger := NewLogger(LoggerConfig{
		ExtraKeys: []string{"requestId"},
	})
	logger.SetOutput(buf)

	ctx := context.WithValue(context.Background(), "requestId", "123")
	logger.WithContext(ctx).Infof("%s logger", "extra")

	var logStructMap map[string]interface{}
	err := json.Unmarshal(buf.Bytes(), &logStructMap)
	assert.Nil(t, err)

	value, ok := logStructMap["requestId"]

	assert.True(t, ok)
	assert.Equal(t, value, "123")
}

func TestWithExtraKeysCaller(t *testing.T) {
	buf := new(bytes.Buffer)
	logger := NewLogger(LoggerConfig{
		ExtraKeys: []string{"requestId"},
	})
	logger.SetOutput(buf)
	log.SetLogger[*zap.Logger](logger)
	ctx := context.WithValue(context.Background(), "requestId", "123")

	_, _, line, ok := runtime.Caller(0)
	log.WithContext(ctx).Info("test")
	log.WithContext(ctx).Infof("%s", "test")
	log.WithContext(ctx).Infow("test", "key", "value")
	assert.True(t, ok)

	decoder := json.NewDecoder(buf)
	for i := 1; i <= 3; i++ {
		var entry map[string]any
		assert.NoError(t, decoder.Decode(&entry))
		assert.Equal(t, "123", entry["requestId"])
		assert.Equal(t, fmt.Sprintf("zap/logger_test.go:%d", line+i), entry["caller"])
	}
}

func BenchmarkNormal(b *testing.B) {
	buf := new(bytes.Buffer)
	log := NewLogger()
	log.SetOutput(buf)
	ctx := context.Background()
	for i := 0; i < b.N; i++ {
		log.WithContext(ctx).Info("normal log")
	}
}

func BenchmarkWithExtraKeys(b *testing.B) {
	buf := new(bytes.Buffer)
	logger := NewLogger(LoggerConfig{
		ExtraKeys: []string{"requestId"},
	})
	logger.SetOutput(buf)
	ctx := context.WithValue(context.Background(), "requestId", "123")
	for i := 0; i < b.N; i++ {
		logger.WithContext(ctx).Info("normal logger")
	}
}

func TestCustomField(t *testing.T) {
	buf := new(bytes.Buffer)
	logger := NewLogger()
	log.SetLogger[*zap.Logger](logger)
	log.SetOutput(buf)
	log.Infow("", "test", "custom")
	var logStructMap map[string]interface{}

	err := json.Unmarshal(buf.Bytes(), &logStructMap)

	assert.Nil(t, err)

	value, ok := logStructMap["test"]

	assert.True(t, ok)
	assert.Equal(t, value, "custom")
}
