#!/bin/sh
# Runs once, on an empty data directory, as the superuser (the postgres
# image's /docker-entrypoint-initdb.d). The modelhub role owns its database;
# the service never holds the superuser password.
set -eu
psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres -v app_pw="$APP_DB_PASSWORD" <<'SQL'
CREATE ROLE modelhub LOGIN PASSWORD :'app_pw';
CREATE DATABASE modelhub OWNER modelhub;
REVOKE ALL ON DATABASE modelhub FROM PUBLIC;
GRANT CONNECT ON DATABASE modelhub TO modelhub;
SQL
