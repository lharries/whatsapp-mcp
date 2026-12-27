.PHONY: build test vet verify

build:
	./whatsapp-bridge/build.sh "$(OUT)"

test:
	cd whatsapp-bridge && CGO_ENABLED=1 go test -count=1 -race ./...

vet:
	cd whatsapp-bridge && CGO_ENABLED=1 go vet ./...

verify:
	.cursor/skills/verify-whatsapp-bridge/scripts/verify
