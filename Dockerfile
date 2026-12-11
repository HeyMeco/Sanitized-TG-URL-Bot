# Use Alpine as the minimal runtime image with root CA certs for HTTPS
FROM alpine:latest

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S bot \
    && adduser -S -G bot -h /app bot

# Accept build argument for the pre-built static binary path
ARG APP_BINARY

WORKDIR /app

# Copy the pre-built binary
COPY ${APP_BINARY} ./sanitizetelebot
RUN chmod +x ./sanitizetelebot && chown -R bot:bot /app

USER bot

# Command to run the application
CMD ["./sanitizetelebot"]
