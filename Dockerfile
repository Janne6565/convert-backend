FROM --platform=$BUILDPLATFORM mirror.gcr.io/library/golang:1.26-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
ENV CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH
RUN go build -trimpath -ldflags="-s -w" -o /out/convert ./cmd/convert
RUN go test -c -o /out/engine.test ./internal/engine && go test -c -o /out/api.test ./internal/api

FROM mirror.gcr.io/library/debian:trixie-slim AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates tini ffmpeg pandoc poppler-utils librsvg2-bin libarchive-tools \
      imagemagick libheif-plugin-aomenc libheif-plugin-dav1d libheif-plugin-libde265 libheif-plugin-x265 \
      libreoffice-writer-nogui libreoffice-calc-nogui libreoffice-impress-nogui \
      fonts-liberation fonts-dejavu-core fonts-crosextra-carlito fonts-crosextra-caladea fonts-noto-color-emoji \
    && rm -rf /var/lib/apt/lists/*
COPY policy.xml /etc/ImageMagick-7/policy.xml
RUN useradd --uid 10001 --create-home convert && install -d -o convert /data
ENV CONVERT_DATA_DIR=/data
USER 10001

# Converts every pair of formats with exactly the tools that ship. CI builds the test target,
# which runs both suites at the same time.
FROM runtime AS test-engine
COPY --from=build /out/engine.test /
ENV CONVERT_REQUIRE_TOOLS=1
RUN /engine.test -test.parallel 4 && touch /tmp/ok

FROM runtime AS test-api
COPY --from=build /out/api.test /
RUN /api.test && touch /tmp/ok

FROM scratch AS test
COPY --from=test-engine /tmp/ok /engine
COPY --from=test-api /tmp/ok /api

FROM runtime
COPY --from=build /out/convert /usr/local/bin/convert-server
EXPOSE 8080
# tini reaps what LibreOffice leaves behind.
ENTRYPOINT ["tini", "--", "convert-server"]
