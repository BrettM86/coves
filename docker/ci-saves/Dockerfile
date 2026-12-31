FROM node:22.23.2-alpine3.24 AS provider
WORKDIR /provider
RUN apk add --no-cache python3 make g++ && npm install --no-audit --no-fund @atproto/pds@0.7.3
CMD ["node", "--input-type=module", "-e", "import {PDS} from '@atproto/pds'; await PDS.run()"]

FROM golang:1.27.4-alpine3.24 AS build
RUN CGO_ENABLED=0 go install github.com/bluesky-social/jetstream-spaces/cmd/jetstream-spaces@v0.0.0-20261201171527-7916fc1dad44

FROM alpine:3.24.4 AS spaces
COPY --from=build /go/bin/jetstream-spaces /usr/bin/
ENTRYPOINT ["jetstream-spaces"]

FROM alpine:3.24.4 AS namespace
RUN apk add --no-cache openssl dnsmasq
COPY init.sh /init.sh
CMD ["sh", "/init.sh"]

FROM golang:1.27.4-alpine3.24 AS runner
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-mod=readonly
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -tags nodynamic -o /usr/bin/coves-server ./cmd/server
RUN go build -o /usr/bin/ci-report ./cmd/ci-report
ENV GOPROXY=off
# Recovery waits for natural credential renewal before testing restart and re-login.
ENTRYPOINT ["sh", "-o", "pipefail", "-c", "go test -tags=e2e,nodynamic -p=1 -parallel=1 -count=1 -timeout=36m -run \"^${1##*.}$\" -json ./tests/e2e/saves | ci-report -allowlist /dev/null \"$@\"", "private-tests"]
