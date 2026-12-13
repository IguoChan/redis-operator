# 在已有 Kind 集群测试 Redis Sentinel

**已有实例只想查看状态时，直接看[只读检查](#inspect-existing)。** 下方的完整演练会创建全新实例、写入测试键、触发切主和重建 Pod。不要在已迁入数据的实例上执行演练或删除命名空间。

这次只创建一个 [RedisSentinel 样例](../config/samples/cache_v1_redissentinel.yaml)，运行 3 个 Redis 和 3 个 Sentinel。另起一个只运行 `sleep` 的临时 Pod，用里面的 `redis-cli` 模拟业务客户端。无需在 Mac 上安装 Redis、配置端口映射或给节点打标签。

**第一次建议按顺序执行 1～8，第 6 步选 A。** 想看 Sentinel 怎样自动判定故障，再从第 5 步重新取当前主地址，第 6 步改选 B。每段先核对预期再继续，命令出错或等待超时就停下排查。所有代码块在仓库根目录的同一个 zsh 或 Bash 终端执行。

样例未开启密码、ACL 或 TLS，请在隔离的测试环境中使用。若已有这次构建的新版 Manager 和配套的 CRD、Webhook，第 3 步可跳过构建及部署，执行 `WORK=$(mktemp -d)` 后进入第 4 步。

![新版 Sentinel 通信架构](diagrams/sentinel-architecture.svg)

沿着图里的客户端路径测两次，一次在切主前，一次在切主后。

```text
redis-client ── 查 mymaster ──▶ <实例>-sentinel:26379 ──▶ 某个 Sentinel
             ◀──────────────── Redis 主节点的 Pod DNS 和 6379
redis-client ── SET / GET ───▶ 该 Pod 的 DNS:6379
```

Service 的地址保持不变。切主后要变的是 Sentinel 返回的 Redis 地址。实验里用命令手动重新发现，实际应用由支持 Sentinel 和主机名的客户端库完成。

## 1. 选定集群，检查旧实例

```sh
kind get clusters
kubectl config get-contexts
```

假设要用的 Kind 集群名为 `multi`，对应 context 为 `kind-multi`。按实际结果修改下面的 `CLUSTER`。后面所有 kubectl 操作都显式带上 context，不切换默认 context。

```sh
CLUSTER=multi
CTX="kind-$CLUSTER"
RUN_ID=$(date +%Y%m%d%H%M%S)
NS="redis-ha-$RUN_ID"
R=redissentinel-sample
IMG="redis-controller:sentinel-$RUN_ID"
OP_NS=redis-operator-system
MANAGER=redis-operator-controller-manager
lab_kubectl() { kubectl --context "$CTX" "$@"; }
ha_kubectl() { lab_kubectl -n "$NS" "$@"; }

printf 'context=%s  namespace=%s  image=%s\n' "$CTX" "$NS" "$IMG"
kind get nodes --name "$CLUSTER"
lab_kubectl get nodes -o wide
lab_kubectl get deployments -A
lab_kubectl api-resources --api-group=cache.iguochan.io -o name |
  while read -r resource; do
    lab_kubectl get "$resource" -A
  done
```

核对节点名和 Kubernetes 版本。首次安装时，最后一条可能没有输出。查询失败、context 不存在或节点对不上时，先解决连接问题。

**这里是升级前的检查点。** 仓库的默认部署会更新集群级 CRD、RBAC、Webhook 和同一个 Manager。它会调谐所有命名空间下的 `Redis` 和 `RedisSentinel`。专用命名空间能隔离本次 Pod 和 PVC，无法隔离 Manager 升级。若有仍需使用的旧实例、另一套同组控制器，或本机还在运行针对该集群的旧版 `make run`，先处理冲突再部署。旧版 hostPath、HA NodePort 和主节点标签路由有[迁移限制](../README.md#迁移与限制)。不要通过删除 CRD 或旧 PVC 来清场。

## 2. 检查 DNS、存储和 Webhook 依赖

```sh
lab_kubectl -n kube-system get pods -l k8s-app=kube-dns
lab_kubectl get storageclass
lab_kubectl get pods -A | grep -E 'local-path|provisioner|cert-manager'
lab_kubectl -n cert-manager get deployments
```

- CoreDNS 应为 Ready。Redis 和 Sentinel 都会解析另一组 Pod 的 DNS。
- 确认有默认 StorageClass 和对应的供应器。Kind 常见的是 `standard (default)` 和 `local-path-provisioner`。样例申请 3 × 1Gi Redis 卷和 3 × 100Mi Sentinel 卷。如果只有非默认存储类，在第 4 步创建前修改样例副本。没有可用供应器时先解决存储问题。
- 默认安装的 cert-manager、cainjector、webhook 三个 Deployment 应就绪。如果安装在其他命名空间，按实际位置检查。已有可用安装就跳过下面的安装命令。

**仅在未安装 cert-manager 时执行。** 先按 [Kubernetes 版本兼容表](https://cert-manager.io/docs/releases/) 选版本，参考 [官方安装说明](https://cert-manager.io/docs/installation/kubectl/)。下面示例 `v1.21.3` 对应 Kubernetes 1.33～1.36。旧版 Kind 节点如 1.27 不能直接套用这个版本。安装会新增集群级组件。

```sh
CM_VERSION=v1.21.3
lab_kubectl apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CM_VERSION/cert-manager.yaml"
for d in cert-manager cert-manager-cainjector cert-manager-webhook; do
  lab_kubectl -n cert-manager rollout status "deployment/$d" --timeout=180s
done
```

## 3. 构建新代码并部署 Operator

在项目根目录执行。每次构建使用一个新标签，避免 Kind 节点沿用上次的镜像。`make docker-build` 会先运行仓库的生成、格式化、vet 和测试，包括本地 envtest。这个过程不会向 Kind 创建单机 Redis。

```sh
make docker-build IMG="$IMG"
make kustomize
PROXY=gcr.io/kubebuilder/kube-rbac-proxy:v0.13.1
docker image inspect redis:7.0 >/dev/null 2>&1 || docker pull redis:7.0
docker image inspect "$PROXY" >/dev/null 2>&1 || docker pull "$PROXY"
kind load docker-image "$IMG" redis:7.0 "$PROXY" --name "$CLUSTER"
```

[Kind 镜像加载](https://kind.sigs.k8s.io/docs/user/quick-start/#loading-an-image-into-your-cluster)完成后，按仓库 `make deploy` 的方式渲染安装清单。这里在临时目录设置镜像，保留仓库里的 `config/manager/kustomization.yaml`，并显式指定目标集群。无需额外执行 `make install` 或 `make deploy`。

```sh
ROOT="$PWD"
WORK=$(mktemp -d)
cp -R config "$WORK/config"
(cd "$WORK/config/manager" && "$ROOT/bin/kustomize" edit set image "controller=$IMG")
bin/kustomize build "$WORK/config/default" > "$WORK/operator.yaml"
grep 'image: ' "$WORK/operator.yaml"
printf '即将部署到 %s，预期 Manager 镜像为 %s\n' "$CTX" "$IMG"
```

确认输出包含本次 `redis-controller:sentinel-...` 和代理镜像，再执行下面的部署。Kustomize 提示 `patchesStrategicMerge` 已弃用时，只要渲染成功、镜像正确即可继续。

```sh
lab_kubectl apply -f "$WORK/operator.yaml"
lab_kubectl wait --for=condition=Established crd/redissentinels.cache.iguochan.io --timeout=60s
lab_kubectl -n "$OP_NS" wait --for=condition=Ready certificate/redis-operator-serving-cert --timeout=180s
lab_kubectl -n "$OP_NS" rollout status "deployment/$MANAGER" --timeout=180s
lab_kubectl -n "$OP_NS" get pods
lab_kubectl -n "$OP_NS" get deployment "$MANAGER" -o jsonpath='{.spec.template.spec.containers[?(@.name=="manager")].image}{"\n"}'
```

预期 Manager Pod 为 `2/2 Running`，最后一行与 `$IMG` 相同。两个容器分别是 Manager 和指标代理。

## 4. 只创建 RedisSentinel

单独复制 HA 样例。不要应用整个 `config/samples` 目录。若命名空间创建提示已存在，换一个全新的测试命名空间，避免复用数据卷。

```sh
lab_kubectl create namespace "$NS"
SAMPLE="$WORK/sentinel.yaml"
cp config/samples/cache_v1_redissentinel.yaml "$SAMPLE"
cat "$SAMPLE"
```

如果没有默认 StorageClass，用编辑器打开 `$SAMPLE`，在 `spec.storage` 下取消 `storageClassName` 的注释并改为实际类名。存储配置创建后不可变。先做服务端试运行，确认 Webhook 可用。

```sh
ha_kubectl create --dry-run=server -f "$SAMPLE"
```

看到 `created (server dry run)` 后再创建。

```sh
ha_kubectl create -f "$SAMPLE"
ha_kubectl wait --for='jsonpath={.status.phase}=Ready' "rss/$R" --timeout=300s
ha_kubectl get rss,sts,pods,pvc,svc -o wide
ha_kubectl get rss "$R" -o jsonpath='{.status.sentinelEndpoint}{"\n"}'
```

如果本机 kubectl 不支持按 JSONPath 等待，用 `ha_kubectl get rss "$R" -w` 观察，等 PHASE 变成 Ready 后按 Ctrl+C 退出观察。如果一直处于 Pending 或出现 Error，直接看第 9 节。

| 检查项 | 本次样例的预期结果 |
| --- | --- |
| RedisSentinel，简写 `rss` | 1 个，`Ready`，发现地址为 `redissentinel-sample-sentinel.<测试命名空间>.svc:26379` |
| StatefulSet 和 Pod | `-redis`、`-sentinel` 各 3/3，共 6 个 Pod |
| PVC | 6 个全部 Bound，包括 Sentinel 用来保存身份及当前主节点的 3 个卷 |
| `$R-redis-headless` | ClusterIP 为 None，提供各个 Redis Pod 的稳定 DNS，端口 6379 |
| `$R-sentinel-headless` | ClusterIP 为 None，供 Redis 启动时按名字逐个询问 Sentinel，端口 26379 |
| `$R-sentinel` | 普通 ClusterIP，供客户端发现当前主节点，端口 26379 |

看不到 `-master` Service、NodePort 或动态角色标签是预期行为。**Ready 只说明两个 StatefulSet 已就绪，探针能收到 PONG。** 复制和仲裁要在下一步单独验证。

现在创建临时客户端。它会让 Pod 总数变成 7，进程只执行 `sleep`，不会启动另一个 Redis 服务。下面的辅助函数都在本机终端定义，实际网络请求从集群内发出。这样能验证 Pod DNS，避免 Mac 直接解析 `.svc` 地址失败。

```sh
ha_kubectl run redis-client --image=redis:7.0 --image-pull-policy=IfNotPresent \
  --restart=Never --command -- sleep 86400
ha_kubectl wait --for=condition=Ready pod/redis-client --timeout=90s

sentinel_cli() {
  ha_kubectl exec redis-client -- redis-cli --raw -h "$R-sentinel" -p 26379 "$@"
}
sentinel_at() {
  local index="$1"
  shift
  ha_kubectl exec "$R-sentinel-$index" -- redis-cli --raw -p 26379 "$@"
}
redis_at() {
  local host="$1"
  shift
  ha_kubectl exec redis-client -- timeout 10 redis-cli --raw -h "$host" -p 6379 "$@"
}
discover_primary() {
  local reply i host
  reply=$(sentinel_cli -d : SENTINEL get-master-addr-by-name mymaster) || return 1
  for i in 0 1 2; do
    host="$R-redis-$i.$R-redis-headless.$NS.svc"
    if [ "$reply" = "$host:6379" ]; then
      printf '%s\n' "$host"
      return 0
    fi
  done
  printf '未识别的主节点地址 %s\n' "$reply" >&2
  return 1
}
show_topology() {
  local i host
  for i in 0 1 2; do
    printf 'sentinel-%s -> ' "$i"
    sentinel_at "$i" -d : SENTINEL get-master-addr-by-name mymaster
  done
  for i in 0 1 2; do
    host="$R-redis-$i.$R-redis-headless.$NS.svc"
    printf '\n%s\n' "$host"
    redis_at "$host" INFO replication | tr -d '\r' |
      grep -E '^(role|connected_slaves|master_host|master_port|master_link_status|master_sync_in_progress):'
  done
}
write_and_wait() {
  printf 'SET operator:demo %s\nWAIT 2 5000\n' "$2" |
    ha_kubectl exec -i redis-client -- timeout 10 redis-cli --raw -h "$1" -p 6379
}
```

## 5. 检查仲裁、发现主节点、写入并等待复制

```sh
sentinel_cli PING
sentinel_cli SENTINEL CKQUORUM mymaster
sentinel_cli SENTINEL MASTER mymaster
sentinel_cli SENTINEL get-master-addr-by-name mymaster
show_topology
```

刚启动时 Sentinel 还在发现副本和其他哨兵。等十几秒后重复上面这段，检查以下四点。

1. `PING` 返回 `PONG`，`CKQUORUM` 返回 `OK`，能看到 3 个可用 Sentinel。
2. `SENTINEL MASTER` 显示 `flags` 为 `master`、`num-slaves` 为 2、`num-other-sentinels` 为 2。
3. 三个 Sentinel 认同同一个地址。全新卷第一次启动通常指向 `redissentinel-sample-redis-0.redissentinel-sample-redis-headless.<命名空间>.svc`，端口 6379。
4. 只有一个 Redis 的 `role:master` 且 `connected_slaves:2`。另两个显示 `role:slave`、`master_link_status:up`、`master_sync_in_progress:0`，`master_host` 指向当前主节点。这里保留 Redis 7 输出的字段名。

先记录真实主机名，后面始终用它识别旧主。若发现地址为空或角色不对，停止演练。

```sh
OLD=$(discover_primary)
printf '切换前主节点 %s\n' "$OLD"
redis_at "$OLD" ROLE | sed -n '1p'
write_and_wait "$OLD" before
```

最后三行预期依次为 `master`、`OK`、`2`。函数在**同一条 Redis 连接**内执行 `SET operator:demo before` 和 `WAIT 2 5000`，确认两个副本应答。若只返回 0 或 1，检查复制关系再重试。[WAIT 的语义](https://redis.io/docs/latest/commands/wait/)仅覆盖该连接之前的写入，无法保证故障时绝对不丢数据。

## 6. 触发一次切主，A 和 B 只选一个

先定义观察函数。它每轮通过普通 Sentinel Service 重新查主，再直连候选节点校验 `ROLE`。短暂查到旧地址时会继续等待。

```sh
wait_for_new_primary() {
  local candidate attempt=0
  while [ "$attempt" -lt 45 ]; do
    if candidate=$(discover_primary) && [ "$candidate" != "$OLD" ] &&
       [ "$(redis_at "$candidate" ROLE | sed -n '1p')" = master ]; then
      printf '%s\n' "$candidate"
      return 0
    fi
    attempt=$((attempt + 1))
    sleep 2
  done
  echo '尚未确认新主，停止写入并检查 Sentinel 日志' >&2
  return 1
}
```

### A. 手动请求切主，适合首次演练

向固定的 `sentinel-0` **只发一次**请求。返回 `OK` 说明请求已受理，选出的节点可能是 1，也可能是 2。[SENTINEL FAILOVER](https://redis.io/docs/latest/operate/oss_and_stack/management/sentinel/) 可以强制发起切换，单靠这一步无法证明自动故障检测有效。

```sh
sentinel_at 0 SENTINEL FAILOVER mymaster
```

继续执行下方的“确认切换结果”，跳过 B。

### B. 让 Sentinel 自动检测主节点无响应

**仅限独立、无业务流量的测试实例。** 如果已经跑完 A，从第 5 步重新确认当前主节点、复制和仲裁都恢复正常。停止其他写入后，给当前主节点发送一次 [CLIENT PAUSE](https://redis.io/docs/latest/commands/client-pause/)，暂停处理所有客户端命令 30 秒。此期间不要对旧主继续发写命令，排队请求可能在恢复时执行。

```sh
if [ -n "$OLD" ] && [ "$OLD" = "$(discover_primary)" ] &&
   [ "$(redis_at "$OLD" ROLE | sed -n '1p')" = master ]; then
  redis_at "$OLD" CLIENT PAUSE 30000 ALL
fi
```

预期返回 `OK`。此时只执行下面的查主命令，先不要重建 Pod。当前代码把主观下线阈值设为 5 秒，暂停期间旧主可能变成 NotReady。这里使用就绪探针，探针失败本身不会重启进程。相比直接删除主 Pod，这样能减少 Pod 快速恢复导致来不及判定故障的情况。30 秒是模拟无响应的时长，无法保证选举一定在期限内完成。

### 确认切换结果

```sh
NEW=$(wait_for_new_primary)
printf '旧主 %s\n新主 %s\n' "$OLD" "$NEW"
ha_kubectl logs -l "name=$R,component=sentinel" --prefix --since=5m --tail=300 |
  grep -E 'sdown|odown|try-failover|elected-leader|switch-master|tilt'
```

`NEW` 应非空且与 `OLD` 不同。A 重点看 `+switch-master`。B 还应能从各哨兵日志中观察到 `+sdown`、`+odown`、选举及切换过程。如果超时或地址不变，保留现场，先看第 9 节，不要连续触发切主。

选择 B 时等满 30 秒再检查旧主。重复下面的只读命令直到三个 Sentinel 都指向 `$NEW`，新主已有两个副本，旧主已降级、上游为 `$NEW` 且同步完成。

```sh
show_topology
redis_at "$NEW" GET operator:demo
```

预期读到 `before`。随后在新主写入，等复制完成，再从旧主读取。

```sh
write_and_wait "$NEW" after
redis_at "$OLD" GET operator:demo
```

预期依次为 `OK`、`2`、`after`。到这里已经验证了发现、切主和复制。下一步专门验证启动脚本。

## 7. 分别重建旧主和一个 Sentinel

这一步只删除两个指定的测试 Pod，保留 PVC。一次只操作一个，等它完全恢复后再继续。以下函数比较 Pod UID，避免刚删除就误读旧 Pod 的 Ready 状态。

```sh
recreate_test_pod() {
  local pod="$1" old_uid new_uid attempt=0
  old_uid=$(ha_kubectl get pod "$pod" -o jsonpath='{.metadata.uid}') || return 1
  ha_kubectl delete pod "$pod" --timeout=90s || return 1
  while [ "$attempt" -lt 60 ]; do
    new_uid=$(ha_kubectl get pod "$pod" --ignore-not-found -o jsonpath='{.metadata.uid}') || return 1
    if [ -n "$new_uid" ] && [ "$new_uid" != "$old_uid" ]; then
      ha_kubectl wait --for=condition=Ready "pod/$pod" --timeout=180s
      return $?
    fi
    attempt=$((attempt + 1))
    sleep 2
  done
  echo '未观察到重建后的 Pod' >&2
  return 1
}
```

### 7.1 旧主重建后能否找对上游

```sh
if [ -n "$OLD" ] && [ -n "$NEW" ] && [ "$OLD" != "$NEW" ] &&
   [ "$NEW" = "$(discover_primary)" ] &&
   [ "$(redis_at "$OLD" ROLE | sed -n '1p')" = slave ]; then
  recreate_test_pod "${OLD%%.*}"
else
  echo '旧主角色或当前主地址不符合预期，跳过重建'
fi
```

`${OLD%%.*}` 从主机名取出 Pod 名，例如 `redissentinel-sample-redis-0`。等新 Pod 就绪后检查。

```sh
ha_kubectl exec "${OLD%%.*}" -- grep '^replicaof ' /data/redis.conf
redis_at "$OLD" INFO replication
redis_at "$OLD" GET operator:demo
show_topology
```

最关键的结果是 **即使旧主叫 redis-0，重建后仍为副本**。`replicaof` 和 `master_host` 指向新主，`master_link_status:up`，能读到 `after`。当前 [Redis 启动脚本](../internal/controller/config.go) 会逐个询问 Sentinel，3 个中至少 2 个返回相同且属于本实例的主节点地址才启动。

### 7.2 Sentinel 重建后能否保留身份和拓扑

确认 Redis 已恢复一主两副本。固定检查同一个 Sentinel，避免普通 Service 将两次查询发往不同的 Pod。

```sh
ID_BEFORE=$(sentinel_at 1 SENTINEL MYID)
printf '重建前 Sentinel ID %s\n' "$ID_BEFORE"
sentinel_at 1 SENTINEL get-master-addr-by-name mymaster
```

确认 ID 非空且地址为新主，再重建它。

```sh
recreate_test_pod "$R-sentinel-1"
ID_AFTER=$(sentinel_at 1 SENTINEL MYID)
printf '重建前 %s\n重建后 %s\n' "$ID_BEFORE" "$ID_AFTER"
sentinel_at 1 SENTINEL get-master-addr-by-name mymaster
sentinel_at 1 SENTINEL CKQUORUM mymaster
show_topology
ha_kubectl get rss,sts,pvc
```

预期 ID 相同，仍返回 `$NEW`，仲裁恢复正常，CR 最终回到 Ready。该 Sentinel 在自己的 PVC 上维护 `/data/sentinel.conf`，只有首次缺少配置文件时才从 ConfigMap 复制初始配置。

## 8. 记录结果，按需清理

建议保留以下结果，方便后续改代码后重复验证。

| 测试点 | 通过条件 |
| --- | --- |
| 部署 | 指定的新镜像，两个 StatefulSet 均 3/3，6 个 PVC 已绑定 |
| 发现与复制 | 3 个 Sentinel 一致，一主两副本，切换前后 WAIT 都返回 2 |
| 切换 | 主地址变化，原键仍为 before，新主可写，旧主读到 after |
| 自动故障检测，仅选 B 时 | 日志有下线判定和选举记录，未手工发起 FAILOVER |
| 重启恢复 | 旧主重建后跟随新主，Sentinel 重建后 ID 不变，主地址正确 |

要继续观察就保留命名空间。若只想移除临时客户端，执行 `ha_kubectl delete pod redis-client`。要完整删除本轮测试数据，先查看范围。

```sh
printf 'context=%s  namespace=%s\n' "$CTX" "$NS"
ha_kubectl get rss,sts,pods,pvc,svc
```

**下面会删除这个命名空间内的全部资源和 PVC，底层数据可能随卷回收而丢失。** 确认这里只有本轮测试资源再执行。

```sh
if [ -n "$RUN_ID" ] && [ "$NS" = "redis-ha-$RUN_ID" ] && [ "$CTX" = "kind-$CLUSTER" ]; then
  lab_kubectl delete namespace "$NS"
fi
```

这会保留集群的 Operator、CRD、Webhook、cert-manager 和加载的镜像。若第 3 步升级过旧 Manager，此操作不会回滚升级。不要为了清理一个样例运行 `make undeploy` 或 `make uninstall`。本机 `$WORK` 只保存本次渲染使用的配置副本，可以按需删除。

## 9. 没有达到预期时怎么查

先收集对应阶段的信息。还未创建样例时只看 Operator 和证书相关命令。

```sh
lab_kubectl -n "$OP_NS" get pods,svc,certificate
lab_kubectl -n "$OP_NS" describe certificate redis-operator-serving-cert
lab_kubectl -n "$OP_NS" logs "deployment/$MANAGER" -c manager --tail=100
ha_kubectl get rss "$R" -o yaml
ha_kubectl get pods,pvc,svc,endpointslices -o wide
ha_kubectl get events --sort-by=.metadata.creationTimestamp
ha_kubectl logs "$R-redis-0" --tail=60
ha_kubectl logs -l "name=$R,component=sentinel" --prefix --tail=80
```

| 现象 | 优先排查 |
| --- | --- |
| Manager 或 Redis 出现 ImagePullBackOff | 用对应命名空间的 `describe pod` 查失败镜像。核对 Kind 集群名、节点架构、新镜像标签和代理镜像 |
| 试运行报 Webhook 拒绝连接或证书错误 | 确认 cert-manager 三个组件、证书 Ready、Manager 已就绪，等待 CA 注入后重试服务端试运行 |
| PVC 长时间 Pending | 查看 `ha_kubectl describe pvc` 和 Pod 事件。若使用 WaitForFirstConsumer，结合调度事件判断是否有可用节点和供应器 |
| Redis 重复打印 Waiting for a Sentinel majority | 启动早期可能短暂出现。持续出现时先检查 Sentinel Pod、卷和两个 Headless Service 的 EndpointSlice。逐个执行 `sentinel_at 0 SENTINEL get-master-addr-by-name mymaster`，将 0 换成 1、2，对比返回的 Pod DNS 和端口 |
| 重建后的 Pod 已 Ready，但通过原 DNS 连接超时 | 对照 Pod IP、EndpointSlice 和客户端的 `getent ahostsv4 <Pod DNS>`。如果解析结果还是旧 IP，等 DNS 缓存刷新后重试。再次核对副本的 `master_link_status` 和三个哨兵的 `SENTINEL REPLICAS mymaster` |
| 迁移后旧 CR 卡在 foregroundDeletion | 如果旧 Pod、StatefulSet、Service 都已删除，核对 Webhook 是否因旧 hostPath 或 NodePort 拒绝终结器更新。修复后的 Webhook 允许在删除过程中减少终结器且保持 spec 不变。等待 Kubernetes 自动重试，保留旧 PVC |
| CR Ready 但不能切换 | 复查 CKQUORUM、两个副本是否在线、三个 Sentinel 的视图。日志出现 TILT 时检查 DNS 延迟和本机资源压力 |
| 本机连接 6378 失败，或转发 26379 后连不上返回的主机名 | 新版 HA 使用集群内地址。用第 4 步的 redis-client 验证完整链路，旧版 Kind 端口映射不再提供写入口 |

单节点 Kind 可以验证 DNS、卷挂载、复制、选举和进程重启。所有 Pod 共用一个故障域，无法据此判断物理节点故障时的可用性。

<a id="inspect-existing"></a>

## 只读检查已有实例

下例使用 `kind-multi` 上的 `redis-ha/redissentinel-sample`。使用现有 Pod 自带的 redis-cli，无需新建客户端。先通过普通 Service 查主，再直接看每个 Redis 的复制状态和各库键数。

```sh
inspect_redis_ha() { kubectl --context kind-multi -n redis-ha "$@"; }
inspect_redis_ha get rss,sts,pods,svc,pvc -o wide
inspect_redis_ha exec redissentinel-sample-sentinel-0 -- redis-cli --raw \
  -h redissentinel-sample-sentinel -p 26379 SENTINEL get-master-addr-by-name mymaster
for i in 0 1 2; do
  printf '\nSentinel %s\n' "$i"
  inspect_redis_ha exec "redissentinel-sample-sentinel-$i" -- redis-cli --raw -p 26379 SENTINEL CKQUORUM mymaster
  printf 'Redis %s\n' "$i"
  inspect_redis_ha exec "redissentinel-sample-redis-$i" -- redis-cli --raw INFO |
    tr -d '\r' | grep -E '^(role|connected_slaves|master_host|master_link_status|master_sync_in_progress|db[0-9]+):'
done
```

健康时三个 CKQUORUM 都返回 OK。Service 查到的节点应为 master，另两个节点应为 slave，复制链路为 up。键数相同只能说明数量一致，迁移验收还需逐项核对数据和过期时间。
