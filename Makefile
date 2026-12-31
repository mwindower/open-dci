TOPO    := lab/topology.clab.yml
PREFIX  := clab-open-dci
BIN     := lab/bin
CLAB    ?= containerlab   # CI: CLAB="sudo containerlab"
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test lint labnode lab-image zebra-image proto proto-check docs-svg website website-serve lab-up lab-check lab-check-quick lab-perf bench-build bench-local lab-down lab-redeploy lab-redeploy-quick lab-capture

build:            ## open-dci and dci-controller binaries (static)
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o $(BIN)/open-dci ./cmd/open-dci
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o $(BIN)/dci-controller ./cmd/dci-controller

test:             ## unit tests (config, rendering, golden files, lab specs)
	go test ./...

lint:             ## what CI checks besides tests
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet ./...
	go vet -tags e2e ./lab/...
	go vet -tags 'e2e perf' ./lab/...

BUF := go run github.com/bufbuild/buf/cmd/buf@v1.76.0

proto:            ## regenerate the Go code of the gRPC API (api/) and lint it
	$(BUF) lint
	$(BUF) generate

proto-check: proto ## CI: the committed generated code must be up to date
	@git diff --exit-code -- api || { echo "api/: generated code is stale, run make proto"; exit 1; }

docs-svg:         ## regenerate the drawings website/static/img/{packet-flow,logical-view}.svg
	go run ./tools/packetflow

website:          ## build the website (website/build); needs Node and npm
	cd website && npm ci && npm run build

website-serve:    ## serve the website locally with live reload
	cd website && npm ci && npm start

labnode:          ## static container entrypoint used by all lab nodes, the fake metal-apiserver, the BMP station
	CGO_ENABLED=0 go build -o $(BIN)/labnode ./lab/cmd/labnode
	CGO_ENABLED=0 go build -o $(BIN)/fakeapi ./lab/cmd/fakeapi
	CGO_ENABLED=0 go build -o $(BIN)/bmpstation ./lab/cmd/bmpstation

FRR_IMAGE ?= quay.io/frrouting/frr:10.4.1
LAB_IMAGE := open-dci-lab:frr-10.4.1

lab-image:        ## the lab's node image: FRR plus the tools the e2e tests need (lab/Dockerfile)
	docker build -q -t $(LAB_IMAGE) --build-arg FRR_IMAGE=$(FRR_IMAGE) lab

# The gateways' image. The commit has gateway-pe (zebra-rs #2982-#2986), which
# is newer than the last nightly package. Keep the tag in lab/topology.clab.yml.
ZEBRA_RS_COMMIT ?= 4024719317c9deb8506ea767aa463de102884899
ZEBRA_IMAGE     := open-dci-lab:zebra-rs-4024719

zebra-image:      ## the gateways' image: zebra-rs from source (lab/zebra/Dockerfile; ~10 min once, then cached)
	docker build -q -t $(ZEBRA_IMAGE) --build-arg ZEBRA_RS_COMMIT=$(ZEBRA_RS_COMMIT) lab/zebra

lab-up: build labnode lab-image zebra-image   ## deploy the lab; the gateways run open-dci, the core dci-controller as sidecar
	$(CLAB) deploy -t $(TOPO)

lab-check:        ## all e2e tests against the running lab (~5 min)
	go test -tags e2e -count=1 -v -timeout 30m ./lab/

# The quick subset: everything that checks the converged lab without breaking
# anything (control and data plane, isolation, health, metrics, status, the
# controller and the API). For every PR and local work; failover, drain,
# withdrawal, self-healing and filter tests run in the full lab-check.
QUICK_TESTS := TestControllerStitchesTenant2|TestAPI|TestAPIConflictsSetAside|TestApplyKeepsSIDs|TestControlPlane|TestDataPlane|TestMTU|TestTenantIsolation|TestNoFallThrough|TestGatewaysHealthy|TestMetrics|TestOpenTelemetry|TestBMP|TestStatusRoutes|TestType5Hygiene|TestBothPathsSameSID|TestGatewaysPeerWithTheirExit|TestGatewaysAreNotTransit|TestFabricHasNoTransportRoutes|TestCoreAnnouncesPerVRF|TestExitLadder|TestAggregation|TestRouteTargetChange

lab-check-quick:  ## the quick, non-disruptive e2e subset (~1-2 min)
	go test -tags e2e -count=1 -v -timeout 15m -run '^($(QUICK_TESTS))$$' ./lab/

lab-redeploy-quick: lab-down lab-up lab-check-quick

lab-perf:         ## failure semantics under load (gateway/exit fails, ping + TCP), against the running lab
	go test -tags 'e2e perf' -count=1 -v -timeout 30m -run TestPerf ./lab/

bench-build:      ## the throughput benchmark, a static binary (docs/throughput.md)
	CGO_ENABLED=0 go build -trimpath -o $(BIN)/dcibench ./lab/cmd/dcibench

# Both sides on this machine: checks the tool, says nothing about a server.
# --pid=host: dcibench pins the kernel threads that poll its veth.
BENCH_ARGS  ?= -vrfs 16 -tenants 1,16 -size 64 -duration 3s
bench-local: bench-build lab-image  ## the benchmark in a container without network (~1 min)
	@for mode in default dci; do \
	  docker run --rm --privileged --pid=host --network none -v $(CURDIR)/$(BIN)/dcibench:/dcibench:ro \
	    $(LAB_IMAGE) /dcibench local -mode $$mode $(BENCH_ARGS) || exit 1; echo; done

lab-down:
	$(CLAB) destroy -t $(TOPO) --cleanup

lab-redeploy: lab-down lab-up lab-check

# SRv6 in VXLAN between gw-a1 and exit-a1 (IPv6 routing header = next header 43)
CAPTURE_NODE ?= exit-a1
CAPTURE_IF   ?= swp3
PING_FROM    ?= m-a
PING_TO      ?= 10.0.32.10
lab-capture:
	docker exec $(PREFIX)-$(CAPTURE_NODE) sh -c 'command -v tcpdump >/dev/null || apk add -q tcpdump'
	docker exec $(PREFIX)-$(CAPTURE_NODE) timeout 5 tcpdump -nni $(CAPTURE_IF) -c 2 'ip6[6] == 43 or (udp port 4789 and udp[8+8+14+6:1] == 43)' & \
	  sleep 1; docker exec $(PREFIX)-$(PING_FROM) ping -c2 -W1 $(PING_TO) >/dev/null; wait
