package controller

import (
	"fmt"
	"strings"

	cachev1 "github.com/IguoChan/redis-operator/api/v1"
)

// Use Kubernetes DNS search domains instead of assuming a cluster.local suffix.
func podDomain(rs *cachev1.RedisSentinel, component string) string {
	return fmt.Sprintf("%s-%s-headless.%s.svc", rs.Name, component, rs.Namespace)
}

func podHosts(rs *cachev1.RedisSentinel, component string, count int32) string {
	var hosts []string
	for i := int32(0); i < count; i++ {
		hosts = append(hosts, fmt.Sprintf("%s-%s-%d.%s", rs.Name, component, i, podDomain(rs, component)))
	}
	return strings.Join(hosts, " ")
}

func redisConfigData(rs *cachev1.RedisSentinel) map[string]string {
	return map[string]string{
		"redis.conf": fmt.Sprintf(`bind 0.0.0.0
port %d
dir /data
appendonly yes
replica-read-only yes
protected-mode no
`, RedisPort),
		"init.sh": fmt.Sprintf(`#!/bin/sh
set -eu
self="$HOSTNAME.%s"
redis_nodes='%s'
sentinels='%s'
redis_port=%d
sentinel_port=%d
quorum=%d

# Each Sentinel contributes at most one exact, in-group host:port per pass.
query_sentinel() {
    reply=$(timeout 3 redis-cli --raw -d : -h "$1" -p "$sentinel_port" \
        SENTINEL get-master-addr-by-name mymaster) || return 0
    for node in $redis_nodes; do
        if [ "$reply" = "$node:$redis_port" ]; then
            echo "$node"
            break
        fi
    done
}

query_sentinels() {
    for sentinel in $sentinels; do
        query_sentinel "$sentinel" &
    done
    wait
}

while :; do
    master=$(query_sentinels | awk -v quorum="$quorum" '++votes[$1] == quorum {print $1}')
    [ -z "$master" ] || break
    echo "Waiting for a Sentinel majority to report the Redis master" >&2
    sleep 2
done

# Sentinel may rewrite this file while Redis runs. On restart always use its current view.
cp /redis-config/redis.conf /data/redis.conf
echo "replica-announce-ip $self" >> /data/redis.conf
if [ "$master" != "$self" ]; then
    echo "replicaof $master $redis_port" >> /data/redis.conf
fi
exec redis-server /data/redis.conf
`, podDomain(rs, "redis"), podHosts(rs, "redis", rs.Spec.RedisReplicas),
			podHosts(rs, "sentinel", rs.Spec.SentinelReplicas), RedisPort, SentinelPort, rs.Spec.SentinelReplicas/2+1),
	}
}

func sentinelConfigData(rs *cachev1.RedisSentinel) map[string]string {
	return map[string]string{
		"sentinel.conf": fmt.Sprintf(`port %d
dir /data
protected-mode no
sentinel resolve-hostnames yes
sentinel announce-hostnames yes
sentinel monitor mymaster %s-redis-0.%s %d %d
sentinel down-after-milliseconds mymaster 5000
sentinel failover-timeout mymaster 10000
sentinel parallel-syncs mymaster 1
`, SentinelPort, rs.Name, podDomain(rs, "redis"), RedisPort, rs.Spec.SentinelReplicas/2+1),
		"init.sh": fmt.Sprintf(`#!/bin/sh
set -eu
# Sentinel owns this writable configuration, including its ID, epoch and current master.
if [ ! -e /data/sentinel.conf ]; then
    cp /sentinel-config/sentinel.conf /data/sentinel.conf.tmp
    echo "sentinel announce-ip $HOSTNAME.%s" >> /data/sentinel.conf.tmp
    mv /data/sentinel.conf.tmp /data/sentinel.conf
fi
exec redis-server /data/sentinel.conf --sentinel
`, podDomain(rs, "sentinel")),
	}
}
