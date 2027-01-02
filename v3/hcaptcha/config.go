package hcaptcha

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/utils/v2"
)

// DefaultSiteVerifyURL is the default URL for the HCaptcha API
const DefaultSiteVerifyURL = "https://api.hcaptcha.com/siteverify"

// Config defines the config for HCaptcha middleware.
type Config struct {
	// SecretKey is the secret key you get from HCaptcha when you create a new application
	SecretKey string
	// ResponseKeyFunc should return the generated pass UUID from the ctx, which will be validated.
	// Tokens longer than 32 KiB are rejected.
	ResponseKeyFunc func(fiber.Ctx) (string, error)
	// SiteVerifyURL is the endpoint URL where the program should verify the given token
	// default value is: "https://api.hcaptcha.com/siteverify"
	SiteVerifyURL string
	// ValidateFunc allows custom validation handling based on the HCaptcha validation result.
	// If set, it is called with the API success status and the current context after siteverify.
	// For secure bot protection, reject requests when success is false.
	// Return nil to continue to the next handler, or return an error to stop the middleware chain.
	// The error goes to Fiber's error handler with the status ValidateFunc set, else the code of a
	// *fiber.Error, else 403. A body or a redirect of ValidateFunc is sent instead.
	// If ValidateFunc is nil, default behavior is used and unsuccessful verification returns 403.
	ValidateFunc func(success bool, c fiber.Ctx) error
}

// DefaultResponseKeyFunc is the default function to get the HCaptcha token from the request body.
// The body may have one gzip or deflate coding, others are refused.
func DefaultResponseKeyFunc(c fiber.Ctx) (string, error) {
	if !cheapToDecode(c) {
		c.Set(fiber.HeaderAcceptEncoding, "gzip, deflate")
		return "", fmt.Errorf("unsupported content encoding")
	}

	data := struct {
		HCaptchaToken string `json:"hcaptcha_token"`
	}{}

	err := json.NewDecoder(bytes.NewReader(c.Body())).Decode(&data)

	if err != nil {
		return "", fmt.Errorf("failed to decode HCaptcha token: %w", err)
	}

	if utils.TrimSpace(data.HCaptchaToken) == "" {
		return "", fmt.Errorf("hcaptcha token is empty")
	}

	return data.HCaptchaToken, nil
}

// cheapToDecode reports whether c.Body() has at most one gzip or deflate coding to undo.
// BodyLimit bounds the size of the result, not the work: br can be slow for its size, and codings add up.
func cheapToDecode(c fiber.Ctx) bool {
	codings := 0
	list := strings.ToLower(strings.Join(c.GetAll(fiber.HeaderContentEncoding), ","))
	for coding := range strings.SplitSeq(list, ",") {
		switch utils.TrimSpace(coding) {
		case "", fiber.StrIdentity:
		case fiber.StrGzip, "x-gzip", fiber.StrDeflate:
			codings++
		default:
			return false
		}
	}
	return codings <= 1
}
