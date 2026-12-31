#!/bin/sh
# What the applecontainer guest, its containers and its builds may open connections
# to: the internet, and of the Mac its DNS and the ports macOS gives a server that
# listens on port 0, as integration tests do. Not the Mac's other ports, the LAN or
# other private ranges. On a qemu host root's firewall decides this instead.
#
# A guardrail: a privileged container is root in the guest and can remove it.
set -eu

mac=$(ip -4 route show default | awk '{ print $3; exit }')
[ -n "$mac" ] || { echo "no default route" >&2; exit 1; }

iptables -N YC-EGRESS
iptables -A YC-EGRESS -m conntrack --ctstate ESTABLISHED,RELATED -j RETURN
iptables -A YC-EGRESS -d "$mac" -p udp --dport 53 -j RETURN
iptables -A YC-EGRESS -d "$mac" -p tcp --dport 53 -j RETURN
iptables -A YC-EGRESS -d "$mac" -p tcp --dport 49152:65535 -j RETURN
for range in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 100.64.0.0/10 169.254.0.0/16; do
  # A reset fails at once; the default ICMP answer only on the first resend.
  iptables -A YC-EGRESS -d "$range" -p tcp -j REJECT --reject-with tcp-reset
  iptables -A YC-EGRESS -d "$range" -j REJECT
done

# dockerd keeps this chain when it exists and runs it before its own rules.
iptables -N DOCKER-USER
iptables -A DOCKER-USER -o eth0 -j YC-EGRESS
iptables -A OUTPUT -o eth0 -j YC-EGRESS

# IPv6 has a route to the Mac only; nothing here uses it.
ip6tables -A OUTPUT -o eth0 -p icmpv6 -j ACCEPT
ip6tables -A OUTPUT -o eth0 -j REJECT
ip6tables -P FORWARD DROP
