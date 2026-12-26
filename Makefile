.PHONY: build test vet

build:
	./whatsapp-bridge/build.sh "$(OUT)"

test:
	cd whatsapp-bridge && CGO_ENABLED=1 go test -count=1 -race ./...

vet:
	cd whatsapp-bridge && CGO_ENABLED=1 go vet ./...
