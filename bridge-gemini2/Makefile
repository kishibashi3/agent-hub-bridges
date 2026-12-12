BINARY := bridge-gemini2
CMD    := ./cmd/bridge

.PHONY: build vet test clean

build:
	go build -o $(BINARY) $(CMD)

vet:
	go vet ./...

test:
	go test ./...

clean:
	rm -f $(BINARY)
