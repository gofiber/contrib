package resumable

import (
	"github.com/gofiber/fiber/v3"
	"github.com/tus/tusd/v2/pkg/handler"
	"github.com/tus/tusd/v2/pkg/memorylocker"
)

// Store keeps the uploads. The stores that come with tusd implement it:
// filestore for local files, s3store, gcsstore and azurestore.
type Store interface {
	handler.DataStore

	// UseIn registers the store and the parts of the tus protocol that it supports.
	UseIn(composer *handler.StoreComposer)
}

// Upload describes an upload.
type Upload = handler.FileInfo

// Config defines the config for the middleware.
type Config struct {
	// Next defines a function to skip this middleware when returned true.
	//
	// Optional. Default: nil
	Next func(c fiber.Ctx) bool

	// Store keeps the uploads.
	//
	// Required.
	Store Store

	// Locker keeps two requests from writing to the same upload at once. By default every
	// New makes its own. Give middlewares that share a store the same one. Prefork needs
	// one that works across processes, such as tusd's filelocker.
	//
	// Optional. Default: memorylocker.New()
	Locker handler.Locker

	// MaxSize is the largest size of an upload in bytes. Fiber's BodyLimit does not
	// apply to uploads.
	//
	// Optional. Default: 0, which is no limit
	MaxSize int64

	// OnCreate runs before an upload is created, and can change its ID, MetaData and
	// Storage. An error refuses the upload and goes to the app's ErrorHandler.
	//
	// For a parallel upload it runs for each part, with IsPartial set, and for the
	// upload that joins them, with their IDs in PartialUploads.
	//
	// Optional. Default: nil
	OnCreate func(c fiber.Ctx, upload *Upload) error

	// OnFinish runs once an upload is stored in full, before the client is told. An
	// error goes to the app's ErrorHandler, but the upload stays.
	//
	// Optional. Default: nil
	OnFinish func(c fiber.Ctx, upload Upload) error
}

func configDefault(cfg Config) Config {
	if cfg.Store == nil {
		panic("resumable: Store is required")
	}
	if cfg.Locker == nil {
		if fiber.IsChild() {
			panic("resumable: Prefork needs a Locker that its processes share, such as tusd's filelocker")
		}
		cfg.Locker = memorylocker.New()
	}
	return cfg
}
