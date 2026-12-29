# The site as one image: both trees, served by Caddy. It holds the member
# pages, so it belongs in a private registry only.

FROM debian:bookworm-slim AS build

RUN set -eu; \
    apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        libstdc++6; \
    rm -rf /var/lib/apt/lists/*

# The releases .github/workflows/build.yml installs. Bump them together, or
# the image and the site on prodeko-vm2 are built by different tools.
ARG HUGO_VERSION=0.166.0
ARG HUGO_SHA256=0e39b901e3f919f1daae05c8ff64f0c14c8a348ef46886d63f8e6d1bb2653885
ARG PAGEFIND_VERSION=1.5.0
ARG PAGEFIND_SHA256=0a10c6d780bc2a61378cfafe01be620a4de8400de4a1eafd180a0015d002000b

RUN set -eu; \
    curl -fsSLo /tmp/hugo.tar.gz \
        "https://github.com/gohugoio/hugo/releases/download/v${HUGO_VERSION}/hugo_extended_${HUGO_VERSION}_linux-amd64.tar.gz"; \
    echo "${HUGO_SHA256}  /tmp/hugo.tar.gz" | sha256sum -c -; \
    tar xzf /tmp/hugo.tar.gz -C /usr/local/bin hugo; \
    curl -fsSLo /tmp/pagefind.tar.gz \
        "https://github.com/pagefind/pagefind/releases/download/v${PAGEFIND_VERSION}/pagefind-v${PAGEFIND_VERSION}-x86_64-unknown-linux-musl.tar.gz"; \
    echo "${PAGEFIND_SHA256}  /tmp/pagefind.tar.gz" | sha256sum -c -; \
    tar xzf /tmp/pagefind.tar.gz -C /usr/local/bin pagefind; \
    rm /tmp/hugo.tar.gz /tmp/pagefind.tar.gz

COPY site /src/site
WORKDIR /src/site

# The steps of build.yml, in its order. The counting endpoint is set for the
# public build alone: check-trees.sh fails if the member tree names it.
RUN set -eu; \
    HUGO_PARAMS_GOATCOUNTER=https://analytics.prodeko.org \
        hugo --minify --cleanDestinationDir; \
    hugo --minify --cleanDestinationDir --environment members; \
    ./check-trees.sh; \
    pagefind --site public; \
    pagefind --site public-members --glob "fi/**/*.html" --force-language fi \
        --output-path public-members/fi/jasenille/pagefind; \
    pagefind --site public-members --glob "en/**/*.html" --force-language en \
        --output-path public-members/en/members/pagefind; \
    ./check-trees.sh


FROM caddy:2.11.9-alpine

COPY Caddyfile /etc/caddy/Caddyfile
COPY --from=build /src/site/public /srv/public
COPY --from=build /src/site/public-members /srv/members

# Caddy's own state, on the one path the cluster lets it write to.
ENV XDG_CONFIG_HOME=/tmp XDG_DATA_HOME=/tmp

USER 1000:1000
EXPOSE 8080
