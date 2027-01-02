// Package hcaptcha is a simple middleware that checks for an HCaptcha UUID
// and then validates it. It returns an error if the UUID is not valid (the request may have been sent by a robot).
package hcaptcha

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/log"
	"github.com/valyala/fasthttp"
	"net/url"
)

// maxTokenLength is generous: issued tokens are a few KiB.
const maxTokenLength = 32 * 1024

// HCaptcha is a middleware handler that checks for an HCaptcha UUID and then validates it.
type HCaptcha struct {
	Config
}

// New creates a new HCaptcha middleware handler.
func New(config Config) fiber.Handler {
	if config.SiteVerifyURL == "" {
		config.SiteVerifyURL = DefaultSiteVerifyURL
	}

	if config.ResponseKeyFunc == nil {
		config.ResponseKeyFunc = DefaultResponseKeyFunc
	}

	h := &HCaptcha{
		config,
	}
	return h.Validate
}

// Validate checks for an HCaptcha UUID and then validates it.
func (h *HCaptcha) Validate(c fiber.Ctx) error {
	token, err := h.ResponseKeyFunc(c)
	if err != nil {
		return fmt.Errorf("%w: error retrieving HCaptcha token: %w", fiber.ErrBadRequest, err)
	}

	if len(token) > maxTokenLength {
		return fmt.Errorf("%w: hcaptcha token is too long", fiber.ErrBadRequest)
	}

	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	// SetBodyRaw keeps this buffer out of the body pool the server reuses for incoming requests.
	req.SetBodyRaw([]byte(url.Values{
		"secret":   {h.SecretKey},
		"response": {token},
	}.Encode()))
	req.Header.SetMethod("POST")
	req.Header.SetContentType("application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("Accept", "application/json")
	req.SetRequestURI(h.SiteVerifyURL)
	res := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(res)

	// Send the request to the HCaptcha API.
	// Error details name network addresses, so they go to the log, not the client.
	// They can repeat text the peer chose, such as the names in its certificate, hence %.512q.
	if err = fasthttp.Do(req, res); err != nil {
		log.Errorf("hcaptcha: error sending request to HCaptcha API: %.512q", err)
		return fiber.NewError(fiber.StatusInternalServerError, "error sending request to HCaptcha API")
	}

	o := struct {
		Success bool `json:"success"`
	}{}

	if err = json.NewDecoder(bytes.NewReader(res.Body())).Decode(&o); err != nil {
		log.Errorf("hcaptcha: error decoding HCaptcha API response: %v", err)
		return fiber.NewError(fiber.StatusInternalServerError, "error decoding HCaptcha API response")
	}

	// Only a 2xx status means that the request succeeded (RFC 9110, section 15).
	if statusCode := res.StatusCode(); statusCode < 200 || statusCode > 299 {
		o.Success = false
	}

	// Execute custom validation if ValidateFunc is defined.
	// ValidateFunc receives the siteverify result and should return an error on validation failure.
	// If ValidateFunc is nil, default behavior rejects unsuccessful verification.
	var validationErr error
	if h.ValidateFunc != nil {
		validationErr = h.ValidateFunc(o.Success, c)
	} else if !o.Success {
		return fiber.NewError(fiber.StatusForbidden, "unable to check that you are not a robot")
	}

	if validationErr != nil {
		statusCode := c.Response().StatusCode()
		statusSet := statusCode != fiber.StatusOK
		if !statusSet {
			statusCode = fiber.StatusForbidden
		}
		// A body or a redirect is ValidateFunc's own answer.
		if c.Written() || statusCode/100 == 3 && c.GetRespHeader(fiber.HeaderLocation) != "" {
			c.Status(statusCode)
			return nil
		}
		refusal := fiber.NewError(statusCode)
		if fiberErr, ok := errors.AsType[*fiber.Error](validationErr); ok {
			if !statusSet {
				return validationErr
			}
			// The text of any other error may be internal.
			refusal.Message = fiberErr.Message
		}
		// %.0w adds the refusal for errors.As and leaves the text as it is.
		return fmt.Errorf("%.0w%w", refusal, validationErr)
	}

	return c.Next()
}
