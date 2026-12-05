package redis

import "fmt"

// ClusterReplicaEndpointCommand renders a shell command that prints a replica's
// numeric client address and port for the local cluster master, if available.
func ClusterReplicaEndpointCommand(tlsArgs string) string {
	return fmt.Sprintf(`nodes=$(redis-cli -h "$(hostname)" -p "${REDIS_PORT}" %s cluster nodes) &&
            printf '%%s\n' "$nodes" | awk '
                function usableIP(ip,    parts, count, i, compressed) {
                    if (ip ~ /:/) {
                        if (ip !~ /^[0-9a-fA-F:]+$/ || ip ~ /:::|^:[^:]|[^:]:$/ ||
                            ip ~ /^[:0]+$/ || ip ~ /^[:0]*:0*1$/ ||
                            tolower(ip) ~ /^[:0]*:ffff:[0-9a-f]+:[0-9a-f]+$/) return 0
                        compressed = gsub(/::/, ":", ip)
                        if (compressed > 1) return 0
                        sub(/^:/, "", ip)
                        sub(/:$/, "", ip)
                        count = split(ip, parts, ":")
                        if (compressed ? count >= 8 : count != 8) return 0
                        for (i = 1; i <= count; i++)
                            if (length(parts[i]) > 4) return 0
                        return 1
                    }
                    if (split(ip, parts, ".") != 4 || parts[1] == 127 || ip == "0.0.0.0") return 0
                    for (i = 1; i <= 4; i++)
                        if (parts[i] !~ /^(0|[1-9][0-9]*)$/ || parts[i] > 255) return 0
                    return 1
                }
                NF >= 8 && $3 ~ /(^|,)myself(,|$)/ && $3 ~ /(^|,)master(,|$)/ {
                    master = $1
                }
                # nofailover disables automatic failover, so keep it eligible here.
                NF >= 8 && $8 == "connected" && $3 ~ /(^|,)slave(,|$)/ &&
                    $3 !~ /(^|,)(myself|master|fail[?]?|handshake|noaddr)(,|$)/ {
                    # The client port precedes the bus port and optional hostname.
                    if (!match($2, /:[0-9]+@[0-9]+(,|$)/)) next
                    host = substr($2, 1, RSTART - 1)
                    port = substr($2, RSTART + 1)
                    sub(/@.*/, "", port)
                    if (host ~ /^\[.*\]$/) host = substr(host, 2, length(host) - 2)
                    if (!($4 in endpoint) && port + 0 > 0 && port + 0 <= 65535 && usableIP(host))
                        endpoint[$4] = host " " port
                }
                END { if (master in endpoint) print endpoint[master] }
            '`, tlsArgs)
}
