FROM docker.io/serversideup/php:8.4-fpm-apache AS runtime

ARG WWW_UID=33
ARG WWW_GID=33

USER root
COPY --from=docker.io/wordpress:cli-2.12.0-php8.4 /usr/local/bin/wp /usr/local/bin/wp
COPY --chmod=644 deny-git.conf /etc/apache2/conf-enabled/aeris-deny-git.conf
COPY --chmod=644 deny-upload-scripts.conf /etc/apache2/conf-enabled/aeris-deny-upload-scripts.conf
RUN apt-get update \
    && apt-get install -y --no-install-recommends mariadb-client openssh-client rsync \
    && rm -rf /var/lib/apt/lists/* \
    && install-php-extensions imagick \
    && docker-php-serversideup-set-id www-data ${WWW_UID}:${WWW_GID} \
    && docker-php-serversideup-set-file-permissions --owner ${WWW_UID}:${WWW_GID}
RUN install -d -m 755 /opt/aeris /opt/aeris-editor-idle
COPY --chmod=644 managed-environment.php /opt/aeris/managed-environment.php
COPY --chmod=644 managed-environment.ini /usr/local/etc/php/conf.d/zz-aeris-managed-environment.ini
COPY --chmod=755 configure-wordpress.sh /etc/entrypoint.d/20-aeris-wordpress.sh
ENV PHP_UPLOAD_MAX_FILE_SIZE=256M \
    PHP_POST_MAX_SIZE=256M \
    AERIS_MANAGED=true \
    AERIS_ENVIRONMENT_TYPE=dev
USER www-data

FROM runtime AS ssh
USER root
RUN apt-get update \
    && apt-get install -y --no-install-recommends openssh-server rsync bash git unzip jq util-linux \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -o root -g root -m 755 /run/sshd \
    && mkdir -p /home/www-data \
    && chown www-data:www-data /home/www-data \
    && usermod -d /home/www-data -s /bin/bash www-data \
    && passwd -d www-data \
    && mv /usr/local/bin/wp /usr/local/bin/wp-real
COPY --chmod=644 sshd_config /etc/ssh/aeris_sshd_config
COPY --chmod=644 ssh-php.ini /usr/local/etc/php/conf.d/zz-aeris-ssh.ini
COPY --chmod=755 ssh-entrypoint.sh /usr/local/bin/aeris-ssh-entrypoint
COPY --chmod=644 editor-idle/package.json editor-idle/extension.js editor-idle/install.js /opt/aeris-editor-idle/
COPY --chmod=755 authorized-keys.sh /usr/local/bin/aeris-authorized-keys
COPY --chmod=755 wp-ssh.sh /usr/local/bin/wp
COPY --chmod=755 ssh-db-client.sh /usr/local/bin/aeris-db-client
RUN ln -s aeris-db-client /usr/local/bin/mysql \
    && ln -s aeris-db-client /usr/local/bin/mariadb \
    && ln -s aeris-db-client /usr/local/bin/mysqldump \
    && ln -s aeris-db-client /usr/local/bin/mariadb-dump
ENV HOME=/home/www-data
COPY --from=docker.io/library/node:22-trixie-slim /usr/local/bin/node /usr/local/bin/node
COPY --from=docker.io/library/node:22-trixie-slim /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
WORKDIR /var/www/html/public
HEALTHCHECK NONE
ENTRYPOINT ["/usr/local/bin/aeris-ssh-entrypoint"]
CMD []

FROM runtime AS development-tools

USER root
RUN apt-get update \
    && apt-get install -y --no-install-recommends git less openssh-client rsync unzip \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /home/www-data \
    && chown www-data:www-data /home/www-data
COPY --from=docker.io/library/node:22-trixie-slim /usr/local/bin/node /usr/local/bin/node
COPY --from=docker.io/library/node:22-trixie-slim /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
    && ln -s /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
ENV HOME=/home/www-data
WORKDIR /var/www/html/public
HEALTHCHECK NONE
USER www-data

FROM development-tools AS setup
COPY --chown=www-data:www-data --chmod=755 setup.sh /usr/local/bin/aeris-site-setup
WORKDIR /var/www/html
ENTRYPOINT ["sh", "/usr/local/bin/aeris-site-setup"]
CMD []

FROM development-tools AS editor
USER root
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends curl ca-certificates util-linux bash \
    && rm -rf /var/lib/apt/lists/* \
    && case "$TARGETARCH" in \
      amd64) sha=cf7e82ca5fe1df664d43a43d900c3c9710f8f3403a5e8d0e18f6a12d10d7401b ;; \
      arm64) sha=3df88f7f1feecce3583ab0109c5f6bf14f90ae3a44939b4257ccd9850ef37a6e ;; \
      *) echo "Unsupported code-server architecture" >&2; exit 1 ;; \
    esac \
    && curl --fail --location --retry 3 "https://github.com/coder/code-server/releases/download/v4.146.0/code-server-4.146.0-linux-${TARGETARCH}.tar.gz" -o /opt/code-server.tar.gz \
    && echo "$sha  /opt/code-server.tar.gz" | sha256sum -c - \
    && mkdir /opt/code-server \
    && tar -xzf /opt/code-server.tar.gz --strip-components=1 -C /opt/code-server \
    && rm /opt/code-server.tar.gz
RUN mv /usr/local/bin/wp /usr/local/bin/wp-real
COPY --chmod=755 wp-ssh.sh /usr/local/bin/wp
COPY --chmod=755 ssh-db-client.sh /usr/local/bin/aeris-db-client
RUN ln -s aeris-db-client /usr/local/bin/mysql \
    && ln -s aeris-db-client /usr/local/bin/mariadb \
    && ln -s aeris-db-client /usr/local/bin/mysqldump \
    && ln -s aeris-db-client /usr/local/bin/mariadb-dump
COPY --chmod=755 editor-entrypoint.sh /usr/local/bin/aeris-editor-entrypoint
COPY --chmod=644 editor-idle/package.json editor-idle/extension.js editor-idle/install.js /opt/aeris-editor-idle/
RUN install -d -m 755 -o www-data -g www-data /home/www-data/.local/share/code-server/User
COPY --chown=www-data:www-data --chmod=644 editor-settings.json /home/www-data/.local/share/code-server/User/settings.json
RUN usermod -d /home/www-data -s /bin/bash www-data \
    && chown -R www-data:www-data /home/www-data
ENTRYPOINT ["/usr/local/bin/aeris-editor-entrypoint"]
CMD []
