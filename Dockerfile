FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/juriona-api ./cmd/juriona-api
RUN CGO_ENABLED=0 go build -o /out/juriona-worker ./cmd/juriona-worker
RUN CGO_ENABLED=0 go build -o /out/juriona-migrate ./cmd/juriona-migrate
RUN CGO_ENABLED=0 go build -o /out/juriona-admin ./cmd/juriona-admin
RUN CGO_ENABLED=0 go build -o /out/juriona-init-secrets ./cmd/juriona-init-secrets

# The PostgreSQL client tools are required by the backup and isolated restore
# jobs. postgres:17-alpine also keeps the runtime aligned with Compose's DB.
FROM postgres:17-alpine
RUN apk add --no-cache libreoffice-writer poppler-utils
RUN addgroup -S juriona && adduser -S -G juriona juriona && addgroup postgres juriona
WORKDIR /app
COPY --from=build /out/juriona-api /usr/local/bin/juriona-api
COPY --from=build /out/juriona-worker /usr/local/bin/juriona-worker
COPY --from=build /out/juriona-migrate /usr/local/bin/juriona-migrate
COPY --from=build /out/juriona-admin /usr/local/bin/juriona-admin
COPY --from=build /out/juriona-init-secrets /usr/local/bin/juriona-init-secrets
COPY --from=build /src/db /app/db
COPY --from=build /src/docs /app/docs
RUN mkdir -p /var/lib/juriona/files /var/lib/juriona/backups && chown -R juriona:juriona /var/lib/juriona /app
USER juriona
EXPOSE 9852
ENTRYPOINT []
CMD ["/usr/local/bin/juriona-api"]
