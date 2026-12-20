FROM node:20.9.0-alpine AS client_builder

WORKDIR /app

COPY ./web/client .
RUN yarn install --immutable
RUN yarn build
RUN yarn cache clean

FROM golang:1.20.6 AS go_builder

WORKDIR /app

RUN apt-get update && apt-get install -y --no-install-recommends git make bash build-essential && rm -rf /var/lib/apt/lists/*
ENV CGO_ENABLED=0
COPY . .
COPY --from=client_builder /app/dist ./web/client/dist
RUN go get -v -t -d ./...
RUN make install-tools
RUN make build

FROM python:3.12-slim AS runtime

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libxml2 libxslt1.1 && rm -rf /var/lib/apt/lists/*
RUN pip install --no-cache-dir --disable-pip-version-check veiled-eye==3.1.0

ENV PYTHONDONTWRITEBYTECODE=1
ENV PYTHONUNBUFFERED=1
ENV VEILED_PHONE_IGNORANT=0
ENV VEILED_PHONE_WEB=0
ENV VEILED_PHONE_REGION=YE

COPY --from=go_builder /app/bin/phoneinfoga /app/phoneinfoga

EXPOSE 5000
ENTRYPOINT ["/app/phoneinfoga"]
CMD ["bot"]
