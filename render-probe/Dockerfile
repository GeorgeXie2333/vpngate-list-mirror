FROM golang:1.26.4-bookworm AS build
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl gcc make patch pkg-config libssl-dev libcap-ng-dev unzip \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY openvpn-socks-udp-source.patch ./
RUN curl --fail --silent --show-error --location \
    https://build.openvpn.net/downloads/releases/openvpn-2.7.10.tar.gz -o openvpn.tar.gz \
    && echo '0584613ade97a5ab67bf3e7b99feaaf6a70d50f8a2600a66cc32ed2458d64d63  openvpn.tar.gz' | sha256sum -c - \
    && tar -xzf openvpn.tar.gz \
    && cd openvpn-2.7.10 \
    && patch --batch --forward --fuzz=0 -p1 < ../openvpn-socks-udp-source.patch \
    && ./configure --disable-dco --disable-plugins --disable-lzo --disable-lz4 --disable-systemd \
    && make -j2 \
    && install -Dm755 src/openvpn/openvpn /out/openvpn
RUN curl --fail --silent --show-error --location \
    https://github.com/Diniboy1123/usque/releases/download/v4.2.1/usque_4.2.1_linux_amd64.zip -o usque.zip \
    && echo '4117e20695078af9c11edecd1a826c009bbc7ea0b7f64458612b4198910bc313  usque.zip' | sha256sum -c - \
    && unzip usque.zip -d /tmp/usque \
    && install -Dm755 /tmp/usque/usque /out/usque
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN PATH="/out:$PATH" CGO_ENABLED=0 go test ./... && CGO_ENABLED=0 go build -trimpath -o /out/render-probe .

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libssl3 libcap-ng0 tini \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /usr/local/bin/
RUN ln -s /usr/local/bin/render-probe /usr/local/bin/vpn-tun-probe \
    && openvpn --version && usque version
USER 65532:65532
EXPOSE 10000
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/render-probe"]
