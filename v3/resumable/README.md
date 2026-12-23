---
id: resumable
---

# Resumable

![Release](https://img.shields.io/github/v/tag/gofiber/contrib?filter=*resumable*)
[![Discord](https://img.shields.io/discord/704680098577514527?style=flat&label=%F0%9F%92%AC%20discord&color=00ACD7)](https://gofiber.io/discord)
![Test](https://github.com/gofiber/contrib/workflows/Test%20Resumable/badge.svg)

Uploads for [Fiber](https://github.com/gofiber/fiber) that continue after a dropped connection. The middleware runs [tusd](https://github.com/tus/tusd), the reference server of the [tus protocol](https://tus.io), so it works with tus clients such as [tus-js-client](https://github.com/tus/tus-js-client) and [Uppy](https://uppy.io).

**Compatible with Fiber v3.**

## Go version support

We only support the latest two versions of Go. Visit [https://go.dev/doc/devel/release](https://go.dev/doc/devel/release) for more information.

## Install

```sh
go get -u github.com/gofiber/fiber/v3
go get -u github.com/gofiber/contrib/v3/resumable
```

## Signature

```go
resumable.New(config resumable.Config) fiber.Handler
```

`New` panics if the config has no `Store`, and with prefork if it has no `Locker`.

The app needs `StreamRequestBody: true` in its `fiber.Config`. Without it, every upload request fails with an error that says so. It also [changes other routes](#what-streamrequestbody-changes).

## Config

| Property | Type | Description | Default |
|:---------|:-----|:------------|:--------|
| Next | `func(fiber.Ctx) bool` | Skips the middleware when it returns true. | `nil` |
| Store | `resumable.Store` | Keeps the uploads. tusd comes with `filestore` for local files, `s3store`, `gcsstore` and `azurestore`. | Required |
| Locker | `handler.Locker` | Keeps two requests from writing to the same upload at once. Every `New` makes its own by default, so middlewares that share a store need a common one. For more than one process, see [Prefork and several servers](#prefork-and-several-servers). | `memorylocker.New()` |
| MaxSize | `int64` | The largest size of an upload in bytes. Fiber's `BodyLimit` doesn't apply to uploads. | `0`, which is no limit |
| OnCreate | `func(fiber.Ctx, *resumable.Upload) error` | Runs before an upload is created, and can change its `ID`, `MetaData` and `Storage`. An error refuses the upload. | `nil` |
| OnFinish | `func(fiber.Ctx, resumable.Upload) error` | Runs once an upload is stored in full, before the client is told. | `nil` |

`resumable.Upload` is tusd's [`handler.FileInfo`](https://pkg.go.dev/github.com/tus/tusd/v2/pkg/handler#FileInfo). Errors from the hooks go to the app's `ErrorHandler`, and so does a failure of the store. tusd answers what the protocol defines, such as a wrong offset.

## Examples

### Take uploads from a web page

```go
package main

import (
	"log"

	"github.com/gofiber/contrib/v3/resumable"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
	"github.com/tus/tusd/v2/pkg/filestore"
)

func main() {
	app := fiber.New(fiber.Config{StreamRequestBody: true})

	// Only for a page on another origin.
	app.Use("/files", cors.New(cors.Config{
		AllowOrigins:  []string{"https://www.example.com"},
		ExposeHeaders: []string{"Location", "Upload-Offset", "Upload-Length"},
	}))

	app.Use("/files", resumable.New(resumable.Config{
		Store:   filestore.New("./uploads"),
		MaxSize: 10 << 30, // 10 GiB
		OnFinish: func(_ fiber.Ctx, upload resumable.Upload) error {
			log.Printf("%q is in %s", upload.MetaData["filename"], upload.Storage["Path"])
			return nil
		},
	}))

	log.Fatal(app.Listen(":3000"))
}
```

On the page, with tus-js-client:

```js
new tus.Upload(file, {
	endpoint: "https://api.example.com/files",
	metadata: { filename: file.name },
	onSuccess: () => console.log("uploaded"),
	onError: (err) => console.error(err),
}).start();
```

### Keep users to their own uploads

Whoever has the URL of an upload can continue or delete it, and a finished one can still be deleted. Here every ID starts with the ID of the user, so the path shows whose upload it is. The last route lets users download their finished files.

```go
package main

import (
	"crypto/rand"
	"log"
	"strings"

	"github.com/gofiber/contrib/v3/resumable"
	"github.com/gofiber/fiber/v3"
	"github.com/tus/tusd/v2/pkg/filestore"
)

// authenticate stands in for your authentication middleware. It believes whatever
// the client sends, so use it only to try this example.
func authenticate(c fiber.Ctx) error {
	user := c.Get("X-User")
	if user == "" {
		return fiber.ErrUnauthorized
	}
	fiber.Locals(c, "folder", user+"/")
	return c.Next()
}

func folder(c fiber.Ctx) string {
	return fiber.Locals[string](c, "folder")
}

func main() {
	store := filestore.New("./uploads")
	app := fiber.New(fiber.Config{StreamRequestBody: true})

	// /files creates uploads, and everything else is at /files/<user>/<id>.
	app.Use("/files", authenticate, func(c fiber.Ctx) error {
		if c.Path() != "/files" && !strings.HasPrefix(c.Path(), "/files/"+folder(c)) {
			return fiber.ErrNotFound
		}
		return c.Next()
	})

	app.Use("/files", resumable.New(resumable.Config{
		Store: store,
		OnCreate: func(c fiber.Ctx, upload *resumable.Upload) error {
			// The parts that a parallel upload is joined from.
			for _, id := range upload.PartialUploads {
				if !strings.HasPrefix(id, folder(c)) {
					return fiber.ErrNotFound
				}
			}
			upload.ID = folder(c) + rand.Text()
			return nil
		},
	}))

	app.Get("/files/:user/:id", func(c fiber.Ctx) error {
		upload, err := store.GetUpload(c, folder(c)+c.Params("id"))
		if err != nil {
			return fiber.ErrNotFound
		}
		info, err := upload.GetInfo(c)
		if err != nil {
			return err
		}
		if info.IsPartial || info.SizeIsDeferred || info.Offset != info.Size {
			return fiber.ErrNotFound // Only a part of a parallel upload, or not finished yet.
		}
		// As an attachment, so that an uploaded page can't run scripts on your site.
		return c.Download(info.Storage["Path"], info.MetaData["filename"])
	})

	log.Fatal(app.Listen(":3000"))
}
```

Check the path for every method, as above. tus clients may send a `DELETE` as a `POST` with an `X-HTTP-Method-Override` header.

## How it works

### Requests

- `POST` creates an upload and answers with its URL in the `Location` header. `PATCH` sends the next part, `HEAD` asks how much has arrived, and `DELETE` removes the upload.
- `GET` goes to the next handler, and so does a `HEAD` without the `Tus-Resumable` header. Whether files can be downloaded is up to the app.
- Mount it with `app.Use("/files", ...)`. If the app sets `SkipUnmatchedRoutes`, use `app.All("/files/*", ...)`, because Fiber then runs middleware only for paths that have a route.

### Interruptions

- Data goes straight to the store, so what has arrived stays there when the connection drops. During a 2 GiB request, the whole process used 12 MiB of memory.
- A client often notices a dropped connection before the server does. When it comes back, the old request ends and makes way.
- `ReadTimeout` covers only the headers and the first 8 KiB of a request, so it doesn't cut uploads off. After that, a request ends when no data has come for 60 seconds, and the client can continue later.
- A shutdown ends running uploads. Clients can continue them when the app is back.

### OnCreate

- `MetaData` is whatever the client sent. Don't use a file name from it as an ID or a path.
- If you set `ID`, make it unique, because `filestore` overwrites an upload that has the same one. Use only ASCII letters, digits and `-._~/` in it.
- If the client doesn't know the size yet, `Size` is 0 and `SizeIsDeferred` is true. `MaxSize` still applies.
- For a parallel upload, it runs for every part and again for the upload that joins them.

### OnFinish

- It runs at most once for each upload, while the client waits for its last answer, so keep it short. If the process dies first, it doesn't run.
- For a parallel upload, it runs only for the joined file. A client can also upload a file as a part and never join it, so don't serve or process an upload that has `IsPartial` set.
- To refuse a file, return `fiber.ErrUnprocessableEntity`, which tus-js-client reports as an error. After a 409, a 423 or a 5xx it may ask how much has arrived, see that nothing is missing and report success.
- An error doesn't delete the upload, so a download route still finds it.
- Leave the file where it is. If the last answer gets lost, the client asks for the upload again, and sends the whole file once more if it is gone.

### What `StreamRequestBody` changes

It applies to the whole app. Fiber used to refuse a body over `BodyLimit` before any handler ran. Now the handler runs, and what happens depends on how it reads the body:

- The binders, `c.FormFile()` and `c.MultipartForm()` return an error. `c.FormValue()` returns its default.
- `c.Body()` returns the text of the error instead of the body, and sets the status to 413. A handler that stores the body has to look at the status first:

  ```go
  body := c.Body()
  if c.Response().StatusCode() == fiber.StatusRequestEntityTooLarge {
  	return fiber.ErrRequestEntityTooLarge
  }
  ```

- `c.Request().Body()`, `c.Request().BodyStream()` and `c.RequestCtx().PostBody()` have no limit any more.
- If a handler answers without reading the body, and more than 256 KiB of it are left, the connection is closed. Some clients then report a broken connection instead of the answer.

### Behind a proxy

A proxy must pass requests on as they arrive. nginx collects them first by default, and in a test nothing of a part that broke off after 20 MB reached the app. With these settings, all 20 MB did:

```nginx
location /files {
	proxy_pass http://127.0.0.1:3000;
	proxy_http_version 1.1; # for requests without a Content-Length
	proxy_request_buffering off;
	client_max_body_size 0;
}
```

The proxy must not change the path either, because the URL that a client gets for its upload is the path that the app sees, such as `/files/<id>`.

### Prefork and several servers

With prefork, use tusd's `filelocker`, and give it the folder of the store:

```go
resumable.New(resumable.Config{
	Store:  filestore.New("./uploads"),
	Locker: filelocker.New("./uploads"),
})
```

- It looks for waiting requests every few seconds. A client that comes back while its old request still runs waited 6 seconds in a test.
- It recognizes left-over locks by the process ID in them. After a crash in a container, a new process may have the same ID, and every request for the upload then fails. Delete the `.lock` files in the folder and its subfolders before you start the app. Don't do that in `main`, because every child process runs it too.

Process IDs mean nothing on another server, so `filelocker` can't be shared between servers. Send each client to the same server every time, or bring a `Locker` that works across servers. See [tusd's page on locks](https://tus.github.io/tusd/advanced-topics/locks/).

## Limits

- **Nothing is cleaned up.** Unfinished uploads stay in the store, and so do the parts of a parallel upload, next to the file that they were joined into. Delete old ones yourself.
- **Handlers in front must not read the body.** Every part would then have to fit into `BodyLimit`, and a dropped connection would lose all of it. If one reads only the start of `BodyStream()`, that piece is missing from the file, and nothing reports it.
- **Refusing an upload that brings data along.** tus-js-client can send data with the request that creates the upload, if `uploadDataDuringCreation` is on. When such an upload is refused, the client may see a broken connection instead of the reason.
- **Small requests can fill the disk.** A client may join finished uploads into a new one, and do so again and again. `MaxSize` only limits each file. Add up `Size` in `OnCreate`, or refuse uploads there that have `IsFinal` set, which rules out parallel uploads.
- **Every request takes about 6 KB for 10 seconds.** tusd keeps it that long after the answer, so 250,000 requests in 5 seconds took 1.4 GB. Put authentication or a rate limiter in front.
- **Protocol.** It speaks tus 1.0 with all the extensions that tusd has for the store. The newer IETF draft isn't supported.
