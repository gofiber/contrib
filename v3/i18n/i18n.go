package i18n

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"unicode"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/gofiber/utils/v2"
	"github.com/nicksnyder/go-i18n/v2/i18n"
	"golang.org/x/text/language"
)

// maxLanguages is how many entries of a language list count. Browsers normally send fewer, and matching slows down with
// each one.
const maxLanguages = 32

// localizerKey is what a request keeps a localizer under: the translator and the language list it was picked for.
type localizerKey struct {
	cfg  *Config
	lang string
}

// I18n exposes thread-safe localization helpers backed by a shared bundle
// and localizer map. Use New to construct an instance during application start
// and reuse it across handlers.
type I18n struct {
	cfg *Config
}

// New prepares a thread-safe i18n container instance.
func New(config ...*Config) *I18n {
	cfg := prepareConfig(config...)

	return &I18n{cfg: cfg}
}

func prepareConfig(config ...*Config) *Config {
	source := configDefault(config...)

	cfg := *source

	if source.AcceptLanguages != nil {
		cfg.AcceptLanguages = append([]language.Tag(nil), source.AcceptLanguages...)
	}

	bundle := i18n.NewBundle(cfg.DefaultLanguage)
	bundle.RegisterUnmarshalFunc(cfg.FormatBundleFile, cfg.UnmarshalFunc)
	cfg.bundle = bundle

	cfg.loadMessages()
	cfg.matcher = language.NewMatcher(bundle.LanguageTags())
	cfg.initLocalizerMap()

	return &cfg
}

func (c *Config) loadMessage(filepath string) {
	buf, err := c.Loader.LoadMessage(filepath)
	if err != nil {
		panic(err)
	}
	if _, err := c.bundle.ParseMessageFileBytes(buf, filepath); err != nil {
		panic(err)
	}
}

func (c *Config) loadMessages() *Config {
	for _, lang := range c.AcceptLanguages {
		bundleFilePath := fmt.Sprintf("%s.%s", lang.String(), c.FormatBundleFile)
		filepath := path.Join(c.RootPath, bundleFilePath)
		c.loadMessage(filepath)
	}
	return c
}

func (c *Config) initLocalizerMap() {
	localizerMap := &sync.Map{}

	for _, lang := range c.AcceptLanguages {
		s := lang.String()
		localizerMap.Store(s, i18n.NewLocalizer(c.bundle, s))
	}

	lang := c.DefaultLanguage.String()
	if _, ok := localizerMap.Load(lang); !ok {
		localizerMap.Store(lang, i18n.NewLocalizer(c.bundle, lang))
	}
	c.localizerMap = localizerMap
}

// requestLocalizer matches lang once and keeps the localizer in the request for its next message. It is not stored in
// localizerMap: the client chooses the value.
func (c *Config) requestLocalizer(ctx fiber.Ctx, lang string) *i18n.Localizer {
	if ctx == nil || ctx.RequestCtx() == nil {
		return c.matchLocalizer(lang)
	}
	// Value may run while another goroutine of the handler stores its localizer, Locals may not.
	if localizer, ok := ctx.RequestCtx().Value(localizerKey{c, lang}).(*i18n.Localizer); ok {
		return localizer
	}
	localizer := c.matchLocalizer(lang)
	ctx.RequestCtx().SetUserValue(localizerKey{c, utils.CopyString(lang)}, localizer)
	return localizer
}

// matchLocalizer returns the localizer for the best match of a browser's list such as "zh-CN,zh;q=0.9,en;q=0.8".
func (c *Config) matchLocalizer(lang string) *i18n.Localizer {
	tags, _, _ := language.ParseAcceptLanguage(languageList(lang))
	_, index, _ := c.matcher.Match(append(tags, c.DefaultLanguage)...)
	// A localizer matches its languages anew for every message, so this one gets the best match only.
	return i18n.NewLocalizer(c.bundle, c.bundle.LanguageTags()[index].String())
}

// languageList returns the first maxLanguages entries of a list with one comma between them. Blanks and commas make no
// other difference, as nginx ignores them when it compares two lists for its cache: a blank ends an entry like a comma,
// and neither does in a quality such as "; q = 0.9".
func languageList(list string) string {
	var entries strings.Builder
	var count int
	var last byte
	for part := range strings.FieldsFuncSeq(list, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		first := part[0]
		if inQuality := first == ';' || first == '=' || last == '=' || last == ';' && (part == "q" || strings.HasPrefix(part, "q=")); !inQuality {
			if count++; count > maxLanguages {
				break
			}
			if count > 1 {
				entries.WriteByte(',')
			}
		}
		entries.WriteString(part)
		last = part[len(part)-1]
	}
	return entries.String()
}

/*
MustLocalize get the i18n message without error handling

	  param is one of these type: messageID, *i18n.LocalizeConfig
	  Example:
		MustLocalize(ctx, "hello") // messageID is hello
		MustLocalize(ctx, &i18n.LocalizeConfig{
				MessageID: "welcomeWithName",
				TemplateData: map[string]string{
					"name": context.Param("name"),
				},
		})
*/
func (i *I18n) MustLocalize(ctx fiber.Ctx, params any) string {
	message, err := i.Localize(ctx, params)
	if err != nil {
		panic(err)
	}
	return message
}

/*
Localize get the i18n message

	 param is one of these type: messageID, *i18n.LocalizeConfig
	 Example:
		Localize(ctx, "hello") // messageID is hello
		Localize(ctx, &i18n.LocalizeConfig{
				MessageID: "welcomeWithName",
				TemplateData: map[string]string{
					"name": context.Param("name"),
				},
		})
*/
func (i *I18n) Localize(ctx fiber.Ctx, params any) (string, error) {
	if i == nil || i.cfg == nil {
		return "", fmt.Errorf("i18n.Localize error: %v", "translator is nil")
	}

	appCfg := i.cfg
	lang := appCfg.LangHandler(ctx, appCfg.DefaultLanguage.String())
	localizer, _ := appCfg.localizerMap.Load(lang)

	if localizer == nil {
		localizer = appCfg.requestLocalizer(ctx, lang)
	}

	var localizeConfig *i18n.LocalizeConfig
	switch paramValue := params.(type) {
	case string:
		localizeConfig = &i18n.LocalizeConfig{MessageID: paramValue}
	case *i18n.LocalizeConfig:
		if paramValue == nil {
			return "", fmt.Errorf("i18n.Localize error: %v", "params is nil")
		}
		localizeConfig = paramValue
	default:
		return "", fmt.Errorf("i18n.Localize error: %v", "unsupported params type")
	}

	loc, ok := localizer.(*i18n.Localizer)
	if !ok {
		return "", fmt.Errorf("i18n.Localize error: %v", "unexpected localizer type")
	}
	message, err := loc.Localize(localizeConfig)
	// go-i18n reports a message that only the default language has as not found, so ask for it in that language.
	if _, missing := errors.AsType[*i18n.MessageNotFoundErr](err); missing {
		fallback, fallbackErr := i18n.NewLocalizer(appCfg.bundle, appCfg.DefaultLanguage.String()).Localize(localizeConfig)
		if _, missing = errors.AsType[*i18n.MessageNotFoundErr](fallbackErr); !missing {
			message, err = fallback, fallbackErr
		}
	}
	if err != nil {
		log.Errorf("i18n.Localize error: %v", err)
		return "", fmt.Errorf("i18n.Localize error: %v", err)
	}
	return message, nil
}
