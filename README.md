# Redis Operator

这是一个学习 Kubebuilder 的项目，支持单机 Redis 和 Redis + Sentinel。原来的单机实践见 [Redis Operator 单机部署](https://juejin.cn/post/7515487645004152871)。

**建议从 [新旧架构对照与代码图解](docs/redis-operator-repair.md) 开始读。** 假设 `redis-0` 宕机，Sentinel 把 `redis-2` 提升为主节点。应用怎样找到它？`redis-0` 重启后怎样知道自己该当副本？图解用同一次故障串起这两条路径。

**升级前请先看迁移说明。** 旧版 HA 的主节点、普通 Redis 和 Sentinel 三个 NodePort 已退出访问路径。单机版仍支持 NodePort。两种模式均使用 PVC，控制器不再创建 hostPath PV。

## 谁负责故障切换

![当前 HA 架构。Operator 调谐 Kubernetes 资源，客户端查询 Sentinel 并直连 Redis 主节点。](docs/diagrams/sentinel-architecture.svg)

上半部分是控制器管理的资源，下半部分是应用建立连接的过程。**26379 用来查地址，6379 用来读写数据。** 建立连接后，普通的 `GET` 和 `SET` 直接发给 Redis。切主时，应用通过 Sentinel 重新发现主节点。

<details>
<summary>对照旧版通信图 · 本机的 6378、6379、26379 分别连到哪里？</summary>

![旧版 HA 架构。Kind 将三个宿主机端口映射到三个 NodePort，Operator 通过 Sentinel Pod IP 查询主节点。](docs/diagrams/sentinel-architecture-old.svg)

旧版应用通过固定的写入 Service 找主节点。图中的绿色路径依赖 Operator 同步角色标签，橙色路径可以命中任一 Redis。详见 [旧版五个 Service 的用途和集群内访问示例](docs/redis-operator-repair.md#old-network)。

</details>

| 组件 | 职责 |
| --- | --- |
| Operator | 调谐 StatefulSet、Service、ConfigMap 和卷申请模板，报告基础设施是否就绪 |
| Kubernetes | 调度、Pod DNS、Service 后端、PVC 和存储供应 |
| Sentinel | 监控 `mymaster`、选主、切换复制关系，持久化最新拓扑 |
| Redis | 启动时从 Sentinel 发现当前主节点，运行期间遵循 Sentinel 的复制配置 |
| 客户端 | 通过 Sentinel 找到主节点、校验角色、断线后重新发现和连接 |

HA 模式只有三个 Service。两个 Headless Service 为 Pod 提供稳定名称，`<实例>-sentinel` 为集群内客户端提供发现入口。客户端需要支持 Sentinel 和主机名解析。图中的 `redis-2` 代表一次切主后的状态，首次部署的初始监控目标是 `redis-0`。

## 本地验证

本仓库使用 Go 1.19 模块、controller-runtime v0.14.4、controller-gen v0.11.3 和 Kubernetes 1.26.1 的 envtest。以下命令不连接当前 kubeconfig 指向的集群。

```sh
go test ./...    # 未指定 KUBEBUILDER_ASSETS 时运行单元和脚本测试
make test        # 生成清单和 DeepCopy、格式化、vet、envtest 和覆盖率
make build
make kustomize
bin/kustomize build config/default > /dev/null
```

envtest 启动独立的 API Server 和 etcd，验证 admission、默认值、调谐和重复写入。它没有调度器、kubelet 或 Redis 进程。下面的演练用于验证完整的数据路径。

只想在已有 Kind 集群验证新版 HA，可以直接按 [Redis Sentinel 分步测试指南](docs/kind-sentinel-test.md) 操作。指南包含旧实例检查、构建和加载新镜像、手动与自动切主、旧主重建、Sentinel 持久化验证和清理步骤。

## 在独立 Kind 测试集群部署

示例适用于 **全新测试环境**。需要可用的集群 DNS、默认 StorageClass 及其供应器、已就绪的 cert-manager。没有默认存储类时，在示例中显式填写 `spec.storage.storageClassName`。不需要配置节点标签或映射主机目录。使用自定义镜像时需包含 `sh`、`redis-server`、`redis-cli`，HA 启动脚本还使用 `timeout` 和 `awk`。示例没有开启 Redis 密码、ACL 或 TLS，请使用隔离网络，勿对公网开放。

```sh
kind create cluster --name redis-lab
kubectl config current-context          # 本节只使用 kind-redis-lab
kubectl --context kind-redis-lab get storageclass
# 按测试集群的版本安装 cert-manager 后，确认组件全部就绪
kubectl --context kind-redis-lab -n cert-manager get pods
```

`make deploy` 使用当前 kubeconfig。下面把测试集群的 kubeconfig 限定在子 shell 中，避免部署到其他集群。

```sh
(
  set -eu
  export KUBECONFIG="$(mktemp)"
  trap 'rm -f "$KUBECONFIG"' EXIT
  kind get kubeconfig --name redis-lab > "$KUBECONFIG"
  test "$(kubectl config current-context)" = kind-redis-lab
  make docker-build IMG=redis-controller:lab
  docker pull redis:7.0
  kind load docker-image redis-controller:lab redis:7.0 --name redis-lab
  make deploy IMG=redis-controller:lab
  kubectl -n redis-operator-system rollout status deployment/redis-operator-controller-manager
)
```

### 单机 Redis

```sh
kubectl --context kind-redis-lab apply -f config/samples/cache_v1_redis.yaml
kubectl --context kind-redis-lab get redis,pvc
kubectl --context kind-redis-lab port-forward svc/redis-sample-svc 6379:6379
# 在另一个终端执行
redis-cli -h 127.0.0.1 -p 6379 PING
```

`status.endpoint` 是集群内 Service 地址。默认 NodePort 是 31000，同一集群的多个单机实例要使用不同端口。示例还启用了 Exporter，需能拉取对应镜像。

### Redis Sentinel

```sh
kubectl --context kind-redis-lab apply -f config/samples/cache_v1_redissentinel.yaml
kubectl --context kind-redis-lab get rss,sts,svc,pvc
kubectl --context kind-redis-lab get rss redissentinel-sample -o yaml
```

默认创建 3 个 Redis 和 3 个 Sentinel，每个 Redis 独占一个 `storage.size` 的 PVC，每个 Sentinel 独占一个 100Mi 的 PVC。两组 Pod 使用相同的存储类。`Ready` 表示两个 StatefulSet 的期望版本和就绪副本数已达标，探针检查的是 `PING`。复制进度和仲裁状态需单独检查。

| 客户端设置 | 默认样例值 |
| --- | --- |
| Sentinel 发现地址 | `redissentinel-sample-sentinel.default.svc:26379` |
| 监控组名 | `mymaster` |
| 实际写入目标 | 由 Sentinel 返回的 Pod 主机名和端口 |
| CR 状态字段 | `status.sentinelEndpoint` |

使用能解析主机名的 Sentinel 客户端。也可以把三个 `redissentinel-sample-sentinel-N.redissentinel-sample-sentinel-headless.default.svc:26379` 分别作为初始地址，N 为 0、1、2。仅转发 26379 端口无法让集群外客户端访问返回的 Pod DNS。TCP 长连接断开时需要重新发现主节点，写入结果未知时要考虑重试的幂等性。

### 在测试集群演练切主

下列命令会在样例实例写一个测试键、请求主动切主并重建两个 Pod。先确认在专用测试集群里执行，且 Redis 副本均已连上、Sentinel 能达成仲裁。使用相同的终端保留变量。

```sh
lab_kubectl() { kubectl --context kind-redis-lab -n default "$@"; }
instance=redissentinel-sample
sentinel_cli() { lab_kubectl exec "$instance-sentinel-0" -- redis-cli --raw -p 26379 "$@"; }
redis_cli_at() { lab_kubectl exec -i "$instance-sentinel-0" -- redis-cli --raw -h "$@"; }
discover_primary() { sentinel_cli SENTINEL get-master-addr-by-name mymaster | head -n 1; }

sentinel_cli SENTINEL ckquorum mymaster
old=$(discover_primary)
echo "$old"
redis_cli_at "$old" INFO replication
printf 'SET operator:demo before\nWAIT 2 5000\n' | redis_cli_at "$old"
```

预期 `SET` 返回 `OK`、`WAIT` 返回 2。确认后再执行下一段。主动切换可避免删除 Pod 后 Pod 很快恢复、Sentinel 来不及触发选举的情况。

```sh
wait_for_new_primary() {
  attempts=0
  while [ "$attempts" -lt 30 ]; do
    candidate=$(discover_primary)
    if [ -n "$candidate" ] && [ "$candidate" != "$old" ] &&
       [ "$(redis_cli_at "$candidate" ROLE | head -n 1)" = master ]; then
      echo "$candidate"
      return 0
    fi
    attempts=$((attempts + 1))
    sleep 2
  done
  echo '未确认新主，停止演练并检查 Sentinel 日志' >&2
  return 1
}

new=
if [ -n "$old" ] && sentinel_cli SENTINEL failover mymaster &&
   new=$(wait_for_new_primary); then
  echo "$new"
  redis_cli_at "$new" GET operator:demo   # 预期 before
  redis_cli_at "$new" SET operator:demo after
fi
```

等复制关系稳定后再逐个重建旧主和一个 Sentinel。确认旧主的 `role:slave`、`master_link_status:up`、上游地址与新主一致，再重启 Sentinel。最后检查 Sentinel 仍返回新主，旧主能读到 `after`。

```sh
if [ -n "$old" ] && [ -n "$new" ] && [ "$old" != "$new" ] && [ "$new" = "$(discover_primary)" ]; then
  lab_kubectl delete pod "${old%%.*}"
  lab_kubectl rollout status "sts/$instance-redis" --timeout=120s
  redis_cli_at "$old" INFO replication
fi
```

确认旧主已完成同步后，再执行最后一步。

```sh
lab_kubectl delete pod "$instance-sentinel-1"
lab_kubectl rollout status "sts/$instance-sentinel" --timeout=120s
lab_kubectl exec "$instance-sentinel-1" -- redis-cli -p 26379 SENTINEL get-master-addr-by-name mymaster
redis_cli_at "$old" GET operator:demo
```

## 迁移与限制

- 旧实例包含 `spec.storage.hostPath` 或 HA 的 `masterNodePort`、`nodePort`、`sentinelNodePort` 时，控制器报告 `Error`，不会替旧实例改路由或搬数据。**升级控制器后，旧主节点 Service 的标签不再维护**。请在升级前先用独立环境、新实例名和备份验证迁移，停写并完成最终同步后再切换客户端。不要直接复用旧 PVC 或只删除旧字段。
- 卷模板和 Sentinel 数量在创建后固定。Redis 总实例数允许在 3 到 7 之间扩容，拒绝直接缩容以防移除当前主节点。同一命名空间内两种 CR 需用不同名称，否则 StatefulSet 同名会报告归属冲突。
- Redis 异步复制存在丢写风险。不同 Pod 应尽量分布在独立故障域。若丢失多数 Sentinel 的持久配置，请先人工确认最新数据并恢复配置，避免把新卷中的初始目标当作最新主节点。单节点 Kind 仅适合功能演练。
- 如果长时间停在 `Pending`，先检查 `status.message`、PVC 绑定、Pod 日志及 Pod DNS。Redis 等不到多数一致答复时不会自行启动。Sentinel 使用主机名，DNS 查询长时间阻塞会影响故障检测。
