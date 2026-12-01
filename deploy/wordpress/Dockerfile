FROM docker.io/serversideup/php:8.4-fpm-apache AS runtime

ARG WWW_UID=33
ARG WWW_GID=33

USER root
COPY --from=docker.io/wordpress:cli-2.12.0-php8.4 /usr/local/bin/wp /usr/local/bin/wp
COPY deny-git.conf /etc/apache2/conf-enabled/aeris-deny-git.conf
RUN apt-get update \
    && apt-get install -y --no-install-recommends mariadb-client openssh-client rsync \
    && rm -rf /var/lib/apt/lists/* \
    && install-php-extensions imagick \
    && docker-php-serversideup-set-id www-data ${WWW_UID}:${WWW_GID} \
    && docker-php-serversideup-set-file-permissions --owner ${WWW_UID}:${WWW_GID}
ENV PHP_UPLOAD_MAX_FILE_SIZE=256M \
    PHP_POST_MAX_SIZE=256M
USER www-data

FROM runtime AS ssh
USER root
RUN apt-get update \
    && apt-get install -y --no-install-recommends openssh-server rsync bash git unzip jq \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /run/sshd /home/www-data \
    && chown www-data:www-data /home/www-data \
    && usermod -d /home/www-data -s /bin/bash www-data \
    && passwd -d www-data \
    && mv /usr/local/bin/wp /usr/local/bin/wp-real
COPY sshd_config /etc/ssh/aeris_sshd_config
COPY ssh-php.ini /usr/local/etc/php/conf.d/zz-aeris-ssh.ini
COPY --chmod=755 ssh-entrypoint.sh /usr/local/bin/aeris-ssh-entrypoint
COPY --chmod=755 authorized-keys.sh /usr/local/bin/aeris-authorized-keys
COPY --chmod=755 wp-ssh.sh /usr/local/bin/wp
COPY --chmod=755 ssh-db-client.sh /usr/local/bin/aeris-db-client
RUN ln -s aeris-db-client /usr/local/bin/mysql \
    && ln -s aeris-db-client /usr/local/bin/mariadb \
    && ln -s aeris-db-client /usr/local/bin/mysqldump \
    && ln -s aeris-db-client /usr/local/bin/mariadb-dump
ENV HOME=/home/www-data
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
COPY --chown=www-data:www-data setup.sh /usr/local/bin/aeris-site-setup
WORKDIR /var/www/html
ENTRYPOINT ["sh", "/usr/local/bin/aeris-site-setup"]
CMD []
