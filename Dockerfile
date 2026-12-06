FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY . .
RUN go mod download
RUN CGO_ENABLED=0 go build -mod=mod -trimpath -o /out/ipay ./cmd/jeepay

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ipay /ipay
ENV HOME=/tmp GIN_MODE=release
EXPOSE 9216
ENTRYPOINT ["/ipay"]
