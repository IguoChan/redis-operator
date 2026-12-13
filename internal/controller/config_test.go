package controller

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cachev1 "github.com/IguoChan/redis-operator/api/v1"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Execute the generated script against a temporary volume. A missing reply file
// simulates timeout and the sleep stub ends a pass without actually waiting.
func runRedisInit(t *testing.T, config map[string]string, host, previous string, replies []string, wait bool) string {
	t.Helper()
	g := NewWithT(t)
	dir := t.TempDir()
	g.Expect(os.Mkdir(filepath.Join(dir, "data"), 0755)).To(Succeed())
	write := func(path, contents string) {
		t.Helper()
		g.Expect(os.WriteFile(filepath.Join(dir, path), []byte(contents), 0755)).To(Succeed())
	}
	filename, args := "redis.conf", "data/redis.conf"
	if _, ok := config["sentinel.conf"]; ok {
		filename, args = "sentinel.conf", "data/sentinel.conf --sentinel"
	}
	write(filename, config[filename])
	if previous != "" {
		write("data/"+filename, previous)
	}
	write("init.sh", strings.NewReplacer("/data/", "data/", "/redis-config/", "./", "/sentinel-config/", "./").Replace(config["init.sh"]))
	write("redis-server", "#!/bin/sh\necho \"$*\"\n")
	write("sleep", "#!/bin/sh\nexit 42\n")
	write("timeout", `#!/bin/sh
set -eu
[ "$1" = 3 ]
shift
exec "$@"
`)
	write("redis-cli", `#!/bin/sh
set -eu
[ "$*" = "--raw -d : -h $5 -p 26379 SENTINEL get-master-addr-by-name mymaster" ]
echo "$5" >> queries
[ -f "$5" ] || exit 124
cat "$5"
`)
	var sentinels []string
	for i, reply := range replies {
		name := fmt.Sprintf("cache-sentinel-%d.cache-sentinel-headless.apps.svc", i)
		sentinels = append(sentinels, name)
		if reply != "" {
			write(name, reply+"\n")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "init.sh")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "HOSTNAME=" + host}
	out, err := cmd.CombinedOutput()
	if wait {
		g.Expect(cmd.ProcessState.ExitCode()).To(Equal(42), string(out))
	} else {
		g.Expect(err).NotTo(HaveOccurred(), string(out))
		g.Expect(strings.TrimSpace(string(out))).To(Equal(args))
	}
	if len(replies) > 0 {
		queries, err := os.ReadFile(filepath.Join(dir, "queries"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(strings.Fields(string(queries))).To(ConsistOf(sentinels))
	}
	data, err := os.ReadFile(filepath.Join(dir, "data", filename))
	g.Expect(err).NotTo(HaveOccurred())
	return string(data)
}

func TestRedisStartupDiscovery(t *testing.T) {
	const (
		domain = ".cache-redis-headless.apps.svc"
		zero   = "cache-redis-0" + domain + ":6379"
		one    = "cache-redis-1" + domain + ":6379"
		two    = "cache-redis-2" + domain + ":6379"
		old    = "replicaof cache-redis-0" + domain + " 6379\n"
	)
	for _, tc := range []struct {
		name, host string
		replies    []string
		master     string
	}{
		{"initial master", "cache-redis-0", []string{zero, zero, zero}, "cache-redis-0"},
		{"old master rejoins as replica", "cache-redis-0", []string{zero, two, two}, "cache-redis-2"},
		{"promoted master restarts", "cache-redis-2", []string{"", two, two}, "cache-redis-2"},
		{"five sentinels", "cache-redis-1", []string{one, zero, zero, one, zero}, "cache-redis-0"},
		{"unreachable", "cache-redis-0", []string{"", "", ""}, ""},
		{"split replies", "cache-redis-0", []string{zero, one, two}, ""},
		{"minority", "cache-redis-0", []string{zero, zero, "", "", ""}, ""},
		{"wrong namespace", "cache-redis-0", []string{zero, "cache-redis-1.cache-redis-headless.other.svc:6379", "cache-redis-1.cache-redis-headless.other.svc:6379"}, ""},
		{"invalid port", "cache-redis-0", []string{zero, "cache-redis-0" + domain + ":6380", "cache-redis-0" + domain + ":6380"}, ""},
		{"malformed", "cache-redis-0", []string{one, one + "\n" + one, ""}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			rs := &cachev1.RedisSentinel{
				ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "apps"},
				Spec:       cachev1.RedisSentinelSpec{RedisReplicas: 3, SentinelReplicas: int32(len(tc.replies))},
			}
			config := runRedisInit(t, redisConfigData(rs), tc.host, old, tc.replies, tc.master == "")
			if tc.master == "" {
				g.Expect(config).To(Equal(old))
				return
			}
			g.Expect(config).To(ContainSubstring("replica-announce-ip " + tc.host + domain + "\n"))
			if tc.master == tc.host {
				g.Expect(config).NotTo(ContainSubstring("replicaof "))
			} else {
				g.Expect(strings.Count(config, "replicaof ")).To(Equal(1))
				g.Expect(config).To(ContainSubstring("replicaof " + tc.master + domain + " 6379\n"))
			}
		})
	}
}

func TestSentinelStartupPersistsState(t *testing.T) {
	g := NewWithT(t)
	rs := &cachev1.RedisSentinel{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "apps"},
		Spec:       cachev1.RedisSentinelSpec{RedisReplicas: 3, SentinelReplicas: 5},
	}
	config := sentinelConfigData(rs)
	fresh := runRedisInit(t, config, "cache-sentinel-1", "", nil, false)
	g.Expect(fresh).To(ContainSubstring("sentinel monitor mymaster cache-redis-0.cache-redis-headless.apps.svc 6379 3\n"))
	g.Expect(fresh).To(ContainSubstring("sentinel announce-ip cache-sentinel-1.cache-sentinel-headless.apps.svc\n"))
	g.Expect(fresh).To(ContainSubstring("sentinel resolve-hostnames yes\n"))
	g.Expect(fresh).To(ContainSubstring("sentinel announce-hostnames yes\n"))

	saved := strings.ReplaceAll(fresh, "cache-redis-0.", "cache-redis-2.") + "sentinel current-epoch 7\n"
	g.Expect(runRedisInit(t, config, "cache-sentinel-1", saved, nil, false)).To(Equal(saved))
}
