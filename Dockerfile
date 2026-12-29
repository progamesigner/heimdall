# syntax=docker/dockerfile:1

FROM golang:1.27.5-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY VERSION ./VERSION
COPY cmd ./cmd
COPY internal ./internal
# modernc.org/sqlite is pure Go, so the binary is static and needs no libc.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=v$(cat VERSION)" -o /out/heimdall ./cmd/heimdall
RUN mkdir /out/data

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /out/heimdall /heimdall
# A new volume takes the owner of this directory, and nonroot has to create the database in it.
COPY --from=build --chown=65532:65532 /out/data /data
# The SQLite file lives on a volume: run one replica.
VOLUME /data
ENV HEIMDALL_DATA=/data
EXPOSE 7841 7842
USER nonroot:nonroot
ENTRYPOINT ["/heimdall"]
CMD ["serve", "-public", "0.0.0.0:7841", "-owner", "0.0.0.0:7842"]
