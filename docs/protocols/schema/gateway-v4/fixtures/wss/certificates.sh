#!/bin/sh
# Generate a short-lived, loopback-only CA and leaf in the test's private scratch directory.
set -eu
umask 077
config="$(dirname "$0")/openssl.cnf"
cd "$1"
openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days 2 -subj '/CN=Metiq WSS fixture CA' \
    -config "$config" -extensions root -keyout ca-key.pem -out ca.pem
openssl req -newkey rsa:2048 -nodes -sha256 -new -subj '/CN=Metiq loopback fixture' \
    -config "$config" -keyout server-key.pem -out server.csr
openssl x509 -req -sha256 -days 1 -in server.csr -set_serial 1 \
    -CA ca.pem -CAkey ca-key.pem -extfile "$config" -extensions server -out server.pem
unlink ca-key.pem
unlink server.csr
