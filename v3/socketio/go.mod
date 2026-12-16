module github.com/gofiber/contrib/v3/socketio

go 1.26.0

require (
	github.com/fasthttp/websocket v1.5.12
	github.com/gofiber/contrib/v3/websocket v1.3.3
	github.com/gofiber/fiber/v3 v3.8.0
	github.com/gofiber/utils/v2 v2.6.6
	github.com/google/uuid v1.6.0
	github.com/stretchr/testify v1.12.1
	github.com/valyala/fasthttp v1.83.0
)

require (
	github.com/gofiber/schema v1.11.2 // indirect
	github.com/klauspost/compress v1.20.5 // indirect
	github.com/mattn/go-colorable v0.1.16 // indirect
	github.com/mattn/go-isatty v0.0.24 // indirect
	github.com/molecule-man/go-brrr v1.3.2-0.20261101111244-7f3bd1ff320b // indirect
	github.com/philhofer/fwd v1.2.1 // indirect
	github.com/savsgio/gotils v0.0.0-20250924091648-bce9a52d7761 // indirect
	github.com/stretchr/objx v0.9.0 // indirect
	github.com/tinylib/msgp v1.6.5 // indirect
	github.com/valyala/bytebufferpool v1.0.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace github.com/gofiber/contrib/v3/websocket => ../websocket

replace github.com/valyala/fasthttp => github.com/ReneWerner87/fasthttp v1.62.1-0.20261215224322-b6aad97483c3
