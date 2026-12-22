module github.com/discordwell/subrouter/internal/poolsim/upstream

go 1.26.0

require (
	github.com/discordwell/subrouter v0.0.0
	github.com/manaflow-ai/subrouter/router v0.0.0
)

require (
	github.com/andybalholm/brotli v1.2.6 // indirect
	github.com/aws/aws-sdk-go-v2 v1.42.1 // indirect
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.4.30 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.7.30 // indirect
	github.com/aws/aws-sdk-go-v2/service/servicequotas v1.35.9 // indirect
	github.com/aws/smithy-go v1.27.3 // indirect
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/klauspost/compress v1.19.0 // indirect
	github.com/manaflow-ai/subrouter v0.1.168-0.20261026020604-ec86e8cb70df // indirect
	golang.org/x/sys v0.44.0 // indirect
)

replace (
	github.com/discordwell/subrouter => ../../..
	github.com/manaflow-ai/subrouter/router => ./router
)
