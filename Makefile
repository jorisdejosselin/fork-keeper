IMAGE := zot.joict.nl/home/fork-keeper

.PHONY: test image
test:
	test -z "$$(gofmt -l .)" && go vet ./...
	go test -race -timeout 90s ./...

# make image VERSION=1.0.0 (tag the repo with v$(VERSION) too: forks call sync.yml at that tag)
image: test
	test -n "$(VERSION)"
	docker buildx build --platform linux/amd64 --build-arg VERSION=v$(VERSION) -t $(IMAGE):$(VERSION) --push .
