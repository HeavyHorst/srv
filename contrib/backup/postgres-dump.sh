#!/bin/sh
# Root's pg_service.conf defines orders; use .pgpass (0600), never argv secrets.
set -eu
exec pg_dump --no-password --format=custom --dbname=service=orders
