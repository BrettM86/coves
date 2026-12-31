#!/bin/sh
set -eu
# There is no network interface except lo. Production clients reject private,
# special-use and loopback addresses, so give lo a namespace-only /32.
test -z "$(ip route show default)"
ip addr add 11.11.11.11/32 dev lo
cd /fixture
umask 077
openssl rand -hex 32 >broker
openssl rand -hex 32 >broker-b
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
  -keyout /tmp/root.key -out ca.crt -subj /CN=delivery-ci
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
  -keyout tls.key -out /tmp/request -subj /CN=coves.social
echo 'subjectAltName=DNS:plc.directory,DNS:coves.social,DNS:*.coves.social,DNS:*.pds.coves.social' >/tmp/extensions
openssl x509 -req -in /tmp/request -CA ca.crt -CAkey /tmp/root.key -days 1 \
  -extfile /tmp/extensions -out tls.crt
chmod 644 ca.crt tls.crt
exec dnsmasq --keep-in-foreground --no-resolv --no-hosts --filter-AAAA --local=/coves.social/plc.directory/ \
  --address=/coves.social/plc.directory/11.11.11.11 --user=root
