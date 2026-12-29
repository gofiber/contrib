package i18n

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gofiber/fiber/v3"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"github.com/nicksnyder/go-i18n/v2/i18n/template"
	"golang.org/x/text/language"
)

func newServer(translator *I18n) *fiber.App {
	app := fiber.New()
	app.Get("/", func(ctx fiber.Ctx) error {
		return ctx.SendString(translator.MustLocalize(ctx, "welcome"))
	})
	app.Get("/:name", func(ctx fiber.Ctx) error {
		return ctx.SendString(translator.MustLocalize(ctx, &i18n.LocalizeConfig{
			MessageID: "welcomeWithName",
			TemplateData: map[string]string{
				"name": ctx.Params("name"),
			},
		}))
	})
	return app
}

var (
	sharedTranslator = New()
	i18nApp          = newServer(sharedTranslator)
)

func makeRequest(lang language.Tag, name string, app *fiber.App) (*http.Response, error) {
	path := "/" + name
	req, _ := http.NewRequestWithContext(context.Background(), "GET", path, nil)
	req.Host = "localhost"
	if lang != language.Und {
		req.Header.Add("Accept-Language", lang.String())
	}
	req.Method = "GET"
	req.RequestURI = path
	resp, err := app.Test(req)
	return resp, err
}

func TestI18nEN(t *testing.T) {
	t.Parallel()
	type args struct {
		lang language.Tag
		name string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "hello world",
			args: args{
				name: "",
				lang: language.English,
			},
			want: "hello",
		},
		{
			name: "hello alex",
			args: args{
				name: "alex",
				lang: language.English,
			},
			want: "hello alex",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := makeRequest(tt.args.lang, tt.args.name, i18nApp)
			assert.Equal(t, err, nil)
			body, err := io.ReadAll(got.Body)
			got.Body.Close()
			assert.Equal(t, err, nil)
			assert.Equal(t, tt.want, string(body))
		})
	}
}

func TestI18nZH(t *testing.T) {
	type args struct {
		lang language.Tag
		name string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "hello world",
			args: args{
				name: "",
				lang: language.Chinese,
			},
			want: "你好",
		},
		{
			name: "hello alex",
			args: args{
				name: "alex",
				lang: language.Chinese,
			},
			want: "你好 alex",
		},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := makeRequest(tt.args.lang, tt.args.name, i18nApp)
			assert.Equal(t, err, nil)
			body, err := io.ReadAll(got.Body)
			got.Body.Close()
			assert.Equal(t, err, nil)
			assert.Equal(t, tt.want, string(body))
		})
	}
}

func TestParallelI18n(t *testing.T) {
	type args struct {
		lang language.Tag
		name string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "hello world",
			args: args{
				name: "",
				lang: language.Chinese,
			},
			want: "你好",
		},
		{
			name: "hello alex",
			args: args{
				name: "alex",
				lang: language.Chinese,
			},
			want: "你好 alex",
		},
		{
			name: "hello peter",
			args: args{
				name: "peter",
				lang: language.English,
			},
			want: "hello peter",
		},
	}
	t.Parallel()
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := makeRequest(tt.args.lang, tt.args.name, i18nApp)
			assert.Equal(t, err, nil)
			body, err := io.ReadAll(got.Body)
			got.Body.Close()
			assert.Equal(t, err, nil)
			assert.Equal(t, tt.want, string(body))
		})
	}
}

func TestTranslatorConcurrentLocalize(t *testing.T) {
	t.Parallel()

	const workers = 64
	var wg sync.WaitGroup
	errCh := make(chan error, workers)

	for i := 0; i < workers; i++ {
		lang := language.English
		if i%2 == 1 {
			lang = language.Chinese
		}
		name := fmt.Sprintf("user-%d", i)
		wg.Add(1)
		go func(lang language.Tag, name string) {
			defer wg.Done()
			resp, err := makeRequest(lang, name, i18nApp)
			if err != nil {
				errCh <- err
				return
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				errCh <- err
				return
			}

			expected := fmt.Sprintf("hello %s", name)
			if lang == language.Chinese {
				expected = fmt.Sprintf("你好 %s", name)
			}
			if string(body) != expected {
				errCh <- fmt.Errorf("unexpected body %q for lang %s", string(body), lang.String())
			}
		}(lang, name)
	}

	wg.Wait()
	close(errCh)

	for err := range errCh {
		assert.NoError(t, err)
	}
}

func TestLocalize(t *testing.T) {
	t.Parallel()
	translator := New()
	app := fiber.New()
	app.Get("/", func(ctx fiber.Ctx) error {
		localize, err := translator.Localize(ctx, "welcome?")
		assert.Equal(t, "", localize)
		return fiber.NewError(500, err.Error())
	})

	app.Get("/:name", func(ctx fiber.Ctx) error {
		name := ctx.Params("name")
		localize, err := translator.Localize(ctx, &i18n.LocalizeConfig{
			MessageID: "welcomeWithName",
			TemplateData: map[string]string{
				"name": name,
			},
		})
		assert.Equal(t, nil, err)
		return ctx.SendString(localize)
	})

	t.Run("test localize", func(t *testing.T) {
		got, err := makeRequest(language.Chinese, "", app)
		assert.Equal(t, 500, got.StatusCode)
		assert.Equal(t, nil, err)
		body, _ := io.ReadAll(got.Body)
		got.Body.Close()
		assert.Equal(t, `i18n.Localize error: message "welcome?" not found in language "zh"`, string(body))

		got, err = makeRequest(language.English, "name", app)
		assert.Equal(t, 200, got.StatusCode)
		assert.Equal(t, nil, err)
		body, _ = io.ReadAll(got.Body)
		got.Body.Close()
		assert.Equal(t, "hello name", string(body))
	})
}

func TestNew_doesNotMutateCallerConfig(t *testing.T) {
	t.Parallel()
	cfg := &Config{
		RootPath:        "./example/localize",
		AcceptLanguages: []language.Tag{language.Chinese, language.English},
	}
	// DefaultLanguage is intentionally left as zero value (language.Und)
	// to verify that New() does not mutate the caller's config.
	originalDefaultLanguage := cfg.DefaultLanguage

	translator := New(cfg)

	assert.NotNil(t, translator)
	assert.Equal(t, originalDefaultLanguage, cfg.DefaultLanguage, "New() must not mutate the caller's Config")
	assert.Equal(t, language.Und, cfg.DefaultLanguage, "caller's DefaultLanguage should remain Und")
}

func TestLocalize_nilReceiver(t *testing.T) {
	t.Parallel()
	var translator *I18n
	localize, err := translator.Localize(nil, "welcome")
	assert.Equal(t, "", localize)
	assert.EqualError(t, err, "i18n.Localize error: translator is nil")
}

func TestLocalize_unsupportedParamsType(t *testing.T) {
	t.Parallel()
	translator := New()
	app := fiber.New()
	app.Get("/", func(ctx fiber.Ctx) error {
		localize, err := translator.Localize(ctx, 42)
		assert.Equal(t, "", localize)
		return fiber.NewError(500, err.Error())
	})
	got, err := makeRequest(language.English, "", app)
	assert.NoError(t, err)
	assert.Equal(t, 500, got.StatusCode)
	body, _ := io.ReadAll(got.Body)
	got.Body.Close()
	assert.Equal(t, "i18n.Localize error: unsupported params type", string(body))
}

func TestLocalize_nilLocalizeConfig(t *testing.T) {
	t.Parallel()
	translator := New()
	app := fiber.New()
	app.Get("/", func(ctx fiber.Ctx) error {
		localize, err := translator.Localize(ctx, (*i18n.LocalizeConfig)(nil))
		assert.Equal(t, "", localize)
		return fiber.NewError(500, err.Error())
	})
	got, err := makeRequest(language.English, "", app)
	assert.NoError(t, err)
	assert.Equal(t, 500, got.StatusCode)
	body, _ := io.ReadAll(got.Body)
	got.Body.Close()
	assert.Equal(t, "i18n.Localize error: params is nil", string(body))
}

func TestMustLocalize_panics(t *testing.T) {
	t.Parallel()
	translator := New()
	app := fiber.New()
	app.Get("/", func(ctx fiber.Ctx) error {
		assert.Panics(t, func() {
			translator.MustLocalize(ctx, "nonexistent_message")
		})
		return nil
	})
	_, err := makeRequest(language.English, "", app)
	assert.NoError(t, err)
}

func Test_defaultLangHandler(t *testing.T) {
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString(defaultLangHandler(nil, language.English.String()))
	})
	app.Get("/test", func(c fiber.Ctx) error {
		return c.SendString(defaultLangHandler(c, language.English.String()))
	})
	t.Parallel()
	t.Run("test nil ctx", func(t *testing.T) {
		var wg sync.WaitGroup
		want := 100
		wg.Add(want)
		for i := 0; i < want; i++ {
			go func() {
				defer wg.Done()
				got, err := makeRequest(language.English, "", app)
				assert.Equal(t, nil, err)
				body, _ := io.ReadAll(got.Body)
				got.Body.Close()
				assert.Equal(t, "en", string(body))
			}()
		}
		wg.Wait()
	})

	t.Run("test query and header", func(t *testing.T) {
		got, err := makeRequest(language.Chinese, "test?lang=en", app)
		assert.Equal(t, nil, err)
		body, _ := io.ReadAll(got.Body)
		got.Body.Close()
		assert.Equal(t, "en", string(body))

		got, err = makeRequest(language.Chinese, "test", app)
		assert.Equal(t, nil, err)
		body, _ = io.ReadAll(got.Body)
		got.Body.Close()
		assert.Equal(t, "zh", string(body))

		got, err = makeRequest(language.Chinese, "test", app)
		assert.Equal(t, nil, err)
		body, _ = io.ReadAll(got.Body)
		got.Body.Close()
		assert.Equal(t, "zh", string(body))
	})
}

func Test_defaultLangHandlerVary(t *testing.T) {
	t.Parallel()

	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		c.Vary(fiber.HeaderOrigin)
		defaultLangHandler(c, language.English.String())
		return c.SendString(defaultLangHandler(c, language.English.String()))
	})

	for target, want := range map[string]string{
		"/":         "Origin, Accept-Language",
		"/?lang=zh": "Origin",
	} {
		for _, lang := range []language.Tag{language.Und, language.Chinese} {
			resp, err := makeRequest(lang, target[1:], app)
			assert.NoError(t, err)
			assert.Equal(t, want, resp.Header.Get(fiber.HeaderVary), "%s with Accept-Language %q", target, lang)
		}
	}
}

func TestLocalizeAcceptLanguageHeader(t *testing.T) {
	t.Parallel()

	for header, want := range map[string]string{
		"zh-CN,zh;q=0.9,en;q=0.8":             "你好", // Chrome
		"zh-CN,zh;q=0.8,en-US;q=0.5,en;q=0.3": "你好", // Firefox
		"zh-CN":                               "你好",
		"fr-FR,fr;q=0.9,zh;q=0.8":             "你好",
		"en-US,en;q=0.9,zh;q=0.8":             "hello",
		"en;q=0.1, zh":                        "你好",
		"fr-FR,fr;q=0.9":                      "hello",
		"*":                                   "hello",
		"not a language":                      "hello",
	} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
		require.NoError(t, err)
		req.Header.Set(fiber.HeaderAcceptLanguage, header)
		resp, err := i18nApp.Test(req)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, want, string(body), "Accept-Language: %s", header)
	}
}

func TestLocalizeAcceptLanguageRepeatedLines(t *testing.T) {
	t.Parallel()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	require.NoError(t, err)
	req.Header.Add(fiber.HeaderAcceptLanguage, "en;q=0.5")
	req.Header.Add(fiber.HeaderAcceptLanguage, "zh")
	resp, err := i18nApp.Test(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, "你好", string(body))
}

func TestLocalizeFallsBackToDefaultLanguage(t *testing.T) {
	t.Parallel()

	translator := New(&Config{
		Loader: LoaderFunc(func(path string) ([]byte, error) {
			if strings.HasSuffix(path, "zh.yaml") {
				return []byte("welcome: 你好"), nil
			}
			return []byte("welcome: hello\nbye: goodbye"), nil
		}),
	})
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendString(translator.MustLocalize(c, "welcome") + ", " + translator.MustLocalize(c, "bye"))
	})

	resp, err := makeRequest(language.MustParse("zh-CN"), "", app)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, "你好, goodbye", string(body))
}

var errPartial = errors.New("cannot render")

// partialParser returns some text together with an error, as a custom template parser may.
type partialParser struct{}

func (partialParser) Cacheable() bool { return false }

func (partialParser) Parse(_, _, _ string) (template.ParsedTemplate, error) {
	return partialTemplate{}, nil
}

type partialTemplate struct{}

func (partialTemplate) Execute(any) (string, error) { return "partial", errPartial }

func TestLocalizeDefaultLanguageFallbackResult(t *testing.T) {
	t.Parallel()

	translator := New(&Config{
		Loader: LoaderFunc(func(path string) ([]byte, error) {
			if strings.HasSuffix(path, "zh.yaml") {
				return []byte("welcome: 你好"), nil
			}
			return []byte("empty: '{{if .show}}visible{{end}}'\nbroken: '{{.name}}'"), nil
		}),
	})
	app := fiber.New()
	app.Get("/", func(c fiber.Ctx) error {
		data := map[string]any{"show": false, "name": "text"}

		message, err := translator.Localize(c, &i18n.LocalizeConfig{MessageID: "empty", TemplateData: data})
		assert.NoError(t, err, "a message may render as empty text")
		assert.Empty(t, message)

		_, err = translator.Localize(c, &i18n.LocalizeConfig{
			MessageID: "broken", TemplateData: data, TemplateParser: partialParser{},
		})
		assert.ErrorContains(t, err, errPartial.Error())

		_, err = translator.Localize(c, "missing")
		assert.Error(t, err)
		return nil
	})

	resp, err := makeRequest(language.MustParse("zh-CN"), "", app)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
}
