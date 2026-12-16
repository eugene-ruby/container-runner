.PHONY: build test race integration fixture native-test check

build:
	CGO_ENABLED=0 GOOS=linux go build -trimpath -o bin/container-runner ./cmd/container-runner

test:
	go test ./...

race:
	go test -race ./...

fixture:
	mkdir -p .tmp/fixture
	CGO_ENABLED=0 GOOS=linux GOARCH=$$(docker info --format '{{.Architecture}}' | sed 's/x86_64/amd64/;s/aarch64/arm64/') go build -o .tmp/fixture/fixture ./testdata/fixture
	cp testdata/fixture/Dockerfile .tmp/fixture/Dockerfile
	docker build -t container-runner-fixture:local .tmp/fixture
	printf 'FROM container-runner-fixture:local\nVOLUME /declared\n' > .tmp/fixture/volume.Dockerfile
	docker build -f .tmp/fixture/volume.Dockerfile -t container-runner-fixture-volume:local .tmp/fixture

integration: fixture
	RUN_DOCKER_TESTS=1 go test -race -count=1 ./...

# Optional isolated Linux process test for development on non-Linux hosts.
native-test:
	mkdir -p .tmp/native/root/run/lock .tmp/native/root/tmp
	CGO_ENABLED=0 GOOS=linux GOARCH=$$(docker info --format '{{.Architecture}}' | sed 's/x86_64/amd64/;s/aarch64/arm64/') go test -c -o .tmp/native/runner-tests ./cmd/container-runner
	cp testdata/native/Dockerfile .tmp/native/Dockerfile
	docker build -t container-runner-native-test:local .tmp/native
	docker run --rm -v /var/run/docker.sock:/var/run/docker.sock -e RUN_DOCKER_TESTS=1 container-runner-native-test:local -test.v

check:
	go vet ./...
	go test -race ./...
