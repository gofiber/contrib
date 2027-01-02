---
id: hcaptcha
---

# HCaptcha

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*hcaptcha*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20hcaptcha/badge.svg)

A simple [HCaptcha](https://hcaptcha.com) middleware to prevent bot attacks.

:::note

Requires Go **1.26** and above

:::

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

:::caution

This middleware only supports Fiber **v3**.

:::

```shell
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/hcaptcha
```

## Signature

```go
hcaptcha.New(config hcaptcha.Config) fiber.Handler
```

## Config

| Property        | Type                               | Description                                                                                                                                                                                                                                                                                  | Default                               |
|:----------------|:-----------------------------------|:---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|:--------------------------------------|
| SecretKey       | `string`                           | The secret key you obtained from the HCaptcha admin panel. This field must not be empty.                                                                                                                                                                                                    | `""`                                  |
| ResponseKeyFunc | `func(fiber.Ctx) (string, error)`  | ResponseKeyFunc should return the token that the captcha provides upon successful solving. By default, it gets the token from the body by parsing a JSON request and returns the `hcaptcha_token` field. That body may have one `gzip` or `deflate` `Content-Encoding`; any other, or more than one, is rejected. The request is rejected when the token is longer than 32 KiB.                 | `hcaptcha.DefaultResponseKeyFunc`     |
| SiteVerifyURL   | `string`                           | This property specifies the API resource used for token authentication.                                                                                                                                                                                                                      | `https://api.hcaptcha.com/siteverify` |
| ValidateFunc    | `func(success bool, c fiber.Ctx) error` | Optional custom validation hook called after siteverify completes. Parameters: `success` (hCaptcha verification result, always `false` when the siteverify response status is not 2xx), `c` (Fiber context). Return `nil` to continue, or return an `error` to stop request processing. If unset, middleware defaults to blocking unsuccessful verification. For secure bot protection, reject when `success == false`. | `nil`                                 |

## Error responses

Errors are returned to Fiber's error handler:

| Case | Status | Body (default error handler) |
|:-----|:-------|:-----------------------------|
| `ResponseKeyFunc` returns an error (for example a missing or empty token) | `400` | `Bad Request: error retrieving HCaptcha token: <error>` |
| The token is longer than 32 KiB | `400` | `Bad Request: hcaptcha token is too long` |
| The siteverify request fails | `500` | `error sending request to HCaptcha API` |
| The siteverify response is not valid JSON | `500` | `error decoding HCaptcha API response` |
| The verification fails and `ValidateFunc` is unset | `403` | `unable to check that you are not a robot` |
| `ValidateFunc` returns an error | the status `ValidateFunc` set, else the code of a `*fiber.Error`, else `403` | `<error>` |

If `ValidateFunc` writes a body or redirects, that response is sent and the error handler does not run. For a failure of your own, such as an unreachable database, return a `*fiber.Error` with a `5xx` code. Any other error counts as a refusal, so an error handler that shows the text of `4xx` errors shows its text too.

The returned error wraps `fiber.ErrBadRequest` and the `ResponseKeyFunc` error, or the `ValidateFunc` error, so `errors.Is` matches them. The cause of a failed siteverify request or response is logged with Fiber's `log` package instead of being sent to the client.

Earlier releases answered a `ResponseKeyFunc` error with `500`, included the underlying network or decoding error in the body of a siteverify failure, and answered a refusal without calling the error handler.

## Example

```go
package main

import (
	"errors"
	"log"

	"github.com/gofiber/contrib/v3/hcaptcha"
	"github.com/gofiber/fiber/v3"
)

const (
    TestSecretKey = "0x0000000000000000000000000000000000000000"
    TestSiteKey   = "20000000-ffff-ffff-ffff-000000000002"
)

func main() {
	app := fiber.New()
	captcha := hcaptcha.New(hcaptcha.Config{
		// Must set the secret key.
		SecretKey: TestSecretKey,
		// Optional custom validation handling.
		ValidateFunc: func(success bool, c fiber.Ctx) error {
			if !success {
				if err := c.Status(fiber.StatusForbidden).JSON(fiber.Map{
					"error":   "HCaptcha validation failed",
					"details": "Please complete the captcha challenge and try again",
				}); err != nil {
					return err
				}
				return errors.New("custom validation failed")
			}
			return nil
		},
	})

	app.Get("/api/", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"hcaptcha_site_key": TestSiteKey,
		})
	})

	// Middleware order matters: place hcaptcha middleware before the final handler.
	app.Post("/api/submit", captcha, func(c fiber.Ctx) error {
		return c.SendString("You are not a robot")
	})

	log.Fatal(app.Listen(":3000"))
}
```
