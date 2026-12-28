#!/bin/sh
# Starts the Redis servers the tests use and prints their addresses as
# NAME=value lines: a plain one, and one with a login and a TLS port.
# Usage: redis.sh <folder for its files>
set -eu
cd "$1"

# Make a CA and a certificate for this machine.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=test-ca -keyout ca.key -out ca.crt 2>/dev/null
openssl req -newkey rsa:2048 -nodes -subj /CN=127.0.0.1 -keyout redis.key -out redis.csr 2>/dev/null
echo 'subjectAltName=IP:127.0.0.1,DNS:localhost' > san
openssl x509 -req -in redis.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile san -out redis.crt 2>/dev/null

# Start both; each writes to a log beside it.
redis-server --bind 127.0.0.1 --port 56379 --save '' --daemonize yes --dir "$1" --logfile plain.log --pidfile "$1/plain.pid" >&2
cat > auth.conf <<EOF
bind 127.0.0.1
port 56380
tls-port 56381
tls-cert-file $1/redis.crt
tls-key-file $1/redis.key
tls-ca-cert-file $1/ca.crt
tls-auth-clients no
save ""
daemonize yes
dir $1
logfile auth.log
pidfile $1/auth.pid
user default off
user app on >app-pass-9 ~* &* +@all
EOF
redis-server auth.conf >&2

echo CACHE_TEST_REDIS=127.0.0.1:56379
echo REDIS_TEST_URL=redis://127.0.0.1:56379/15
echo CACHE_TEST_REDIS_AUTH=127.0.0.1:56380
echo CACHE_TEST_REDIS_TLS=127.0.0.1:56381
echo CACHE_TEST_REDIS_CA="$1/ca.crt"
