FROM golang:1.27 AS build
WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /session-agent main.go

FROM gcr.io/distroless/static:nonroot
COPY --from=build /session-agent /session-agent
# Agent Substrate sends plain requests to port 80.
USER 0:0
ENTRYPOINT ["/session-agent"]
