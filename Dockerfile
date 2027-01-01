
ARG GO_IMAGE=golang:1.26.12-bookworm
# Build and runtime share the same Wolfi base: it is glibc based, its packages
# are patched continuously, and the machinery links against the FFmpeg libraries
# of the runtime image, so both stages need the same FFmpeg version. The digest
# pins the base; `apk upgrade` takes the newer fixes.
ARG RUNTIME_IMAGE=cgr.dev/chainguard/wolfi-base:latest@sha256:b21adfae7b9dbb0d111b082ad484b38ec007d86b3bdc5b67b2bdeafbeebb82d1
ARG VERSION=0.0.0
FROM ${GO_IMAGE} AS go

FROM ${RUNTIME_IMAGE} AS build-machinery
LABEL AUTHOR=uug.ai

# Re-declare VERSION inside this stage so the value passed via
# `--build-arg VERSION=...` (e.g. the release tag) is available below.
# ARGs declared before the first FROM are not visible inside build stages.
ARG VERSION
ARG TARGETARCH

ENV GOROOT=/usr/local/go
ENV GOPATH=/go
ENV PATH=$GOPATH/bin:$GOROOT/bin:/usr/local/lib:$PATH
ENV GOSUMDB=off

##########################################
# Installing some additional dependencies.

COPY --from=go /usr/local/go /usr/local/go
RUN apk upgrade --no-cache && apk add --no-cache \
	build-base git pkgconf ca-certificates-bundle libatomic 'ffmpeg-9.1-dev>=9.1-r1'

##############################################################################
# Copy dependency metadata first so module downloads can be cached separately.

RUN mkdir -p /go/src/github.com/kerberos-io/agent
WORKDIR /go/src/github.com/kerberos-io/agent/machinery
COPY machinery/go.mod machinery/go.sum ./
RUN go mod download

##############################################################################
# Copy the rest of the source after dependencies are primed.

COPY machinery ./
RUN rm -rf .env

##################
# Build Machinery

RUN RESOLVED_VERSION="${VERSION:-0.0.0}" && \
	printf '%s' "${RESOLVED_VERSION}" > version && \
	BUILD_TAGS=timetzdata,netgo,osusergo && \
	case "${TARGETARCH:-$(go env GOARCH)}" in amd64|arm64) BUILD_TAGS="moq,${BUILD_TAGS}" ;; esac && \
	go build -o main -tags "${BUILD_TAGS}" --ldflags "-s -w -X github.com/kerberos-io/agent/machinery/src/utils.VERSION=${RESOLVED_VERSION}" . && \
	mkdir -p /agent && \
	mv main /agent && \
	mv version /agent && \
	mv data /agent && \
	mkdir -p /agent/data/cloud && \
	mkdir -p /agent/data/snapshots && \
	mkdir -p /agent/data/log && \
	mkdir -p /agent/data/recordings && \
	mkdir -p /agent/data/capture-test && \
	mkdir -p /agent/data/config

####################################
# Let's create a /dist folder containing just the files necessary for runtime.
# Later, it will be copied as the / (root) of the output image.

WORKDIR /dist
RUN cp -r /agent ./

####################################################################################
# This will collect dependent libraries so they're later copied to the final image.

RUN /dist/agent/main version

FROM node:22-alpine AS build-ui

RUN apk update && apk upgrade --available && sync

########################
# Build Web (React app)

RUN mkdir -p /go/src/github.com/kerberos-io/agent/machinery/www
WORKDIR /go/src/github.com/kerberos-io/agent/ui
COPY ui/package.json ui/yarn.lock ./
RUN yarn config set network-timeout 300000 && yarn --frozen-lockfile
COPY ui ./
RUN yarn build

####################################
# Let's create a /dist folder containing just the files necessary for runtime.
# Later, it will be copied as the / (root) of the output image.

WORKDIR /dist
RUN mkdir -p ./agent && cp -r /go/src/github.com/kerberos-io/agent/machinery/www ./agent/

############################################
# Publish main binary to GitHub release

FROM ${RUNTIME_IMAGE}

############################
# Protect by non-root user.

# The agent user keeps the ids 999:999 and the video group 44, so existing
# volumes with configuration and recordings stay writable.

RUN apk upgrade --no-cache && \
	apk add --no-cache ca-certificates-bundle curl 'ffmpeg-9.1>=9.1-r1' libatomic libcap-utils libstdc++ && \
	sed -i 's/^video:x:[0-9]*:/video:x:44:/' /etc/group && grep -q '^video:x:44:' /etc/group && \
	addgroup -S -g 999 kerberosio && \
	adduser -S -D -u 999 -G kerberosio -h /home/agent -s /bin/sh agent && \
	addgroup agent video && \
	chmod 0755 /home/agent

#################################
# Copy files from previous images

COPY --chown=0:0 --from=build-machinery /dist /
COPY --chown=0:0 --from=build-ui /dist /

##################
# Try running agent

RUN mv /agent/* /home/agent/
RUN /home/agent/main version

#######################
# Make template config

RUN cp /home/agent/data/config/config.json /home/agent/data/config.template.json

###########################
# Set permissions correctly

RUN chown -R agent:kerberosio /home/agent/data
RUN chown -R agent:kerberosio /home/agent/www

###########################
# Grant the necessary root capabilities to the process trying to bind to the privileged port
RUN setcap 'cap_net_bind_service=+ep' /home/agent/main

###################
# Run non-root user

USER agent

######################################
# By default the app runs on port 80

EXPOSE 80

######################################
# Check if agent is still running

HEALTHCHECK CMD curl --fail "http://localhost:${AGENT_PORT:-80}/health" || exit 1

###################################################
# Leeeeettttt'ssss goooooo!!!
# Run the shizzle from the right working directory.
WORKDIR /home/agent
CMD ["./main", "-action", "run"]