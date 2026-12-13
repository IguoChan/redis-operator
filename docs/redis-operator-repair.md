# Redis Operator 修复方案与架构图解

假设你在 0 号节点上写入了一条数据。几分钟后它宕机，Sentinel 选中了 2 号。这时有三个不同的问题。

| 问题 | 由谁处理 | 去哪里看 |
| --- | --- | --- |
| 0 号 Pod 没了，谁再拉起一个同名 Pod？ | Kubernetes 的 StatefulSet 控制器 | [资源调谐](#reconcile) |
| 0 号回来以后，应该跟谁复制？ | Redis 的启动脚本读取 Sentinel 记录，运行期间由 Sentinel 调整复制关系 | [首次启动和重启](#startup) |
| 下一次写入应该发给谁？ | 应用的 Sentinel 客户端重新发现当前主节点 | [故障切换时序](#failover) |

**Pod 名字标识的是一个实例，主节点描述的是它此刻的角色。** StatefulSet 能恢复名为 `redis-0` 的 Pod 和它的卷。这个名字无法告诉我们，宕机期间有没有别的节点被提升为主节点。

下文用 [HA 样例](../config/samples/cache_v1_redissentinel.yaml) 的 3 个 Redis 和 3 个 Sentinel 举例。为便于读图，省略实例名前缀，把 `redissentinel-sample-redis-2` 简写成 `redis-2`。选择 2 号作为示例，实际晋升哪一个副本由 Sentinel 决定。

## 1. 同一次故障，新旧设计各要等什么

![旧版在切主后同步 Pod 标签和 Service 后端。新版由应用查询 Sentinel，旧主重启也查询 Sentinel。](diagrams/failover-comparison.svg)

两版的选主工作都由 Sentinel 完成。旧版多做了一件事，把“谁是主节点”复制进 Kubernetes 的路由配置。这样普通 Redis 客户端只要知道一个固定的写入口就能工作，代价是切主之后还要等这个入口更新。

<a id="old-network"></a>

### 旧版的五个 Service 分别给谁用

![旧版通信图。紫色路径查询 Sentinel，绿色路径连接带主标签的 Redis，橙色路径连接任一 Redis。蓝色虚线是 Operator 向 Sentinel Pod 直接查主。](diagrams/sentinel-architecture-old.svg)

图中沿用[旧版 Kind 端口映射](https://github.com/IguoChan/redis-operator/blob/eb17144d1ee6f141337d1d2c9289cf2e2470c130/README.md#L87-L116)和[旧版 Service 定义](https://github.com/IguoChan/redis-operator/blob/eb17144d1ee6f141337d1d2c9289cf2e2470c130/internal/controller/redissentinel_controller.go#L357-L498)。三条横线是三种独立的连接。**旧版应用走绿色路径就能写入，无需先走紫色路径。** 图里假设切主已完成，标签已同步，0 号也已作为副本回归。可以与[新版通信图](#current-network)对照阅读。

#### 从哪里发起连接，决定了要填哪个地址

以旧样例 `redissentinel-sample` 为例。下面每一行的前两个地址面向不同位置的客户端，都能访问同一个 Service。集群内一列假设应用 Pod 与 Redis 处于同一命名空间。

| 想做什么 | 在本机运行 redis-cli | 在集群内的应用 Pod 中 | 最终连接的 Pod |
| --- | --- | --- | --- |
| 写入主节点 | `127.0.0.1:6378` | `redissentinel-sample-redis-master:6378` | 带 `redis-role=master` 标签的 Redis，监听 6379 |
| 连接任一 Redis | `127.0.0.1:6379` | `redissentinel-sample-redis:6379` | 主节点或副本，监听 6379 |
| 向 Sentinel 查主 | `127.0.0.1:26379` | `redissentinel-sample-sentinel:26379` | 一个可用的 Sentinel，监听 26379 |

**以绿色写入路径为例**，本机的 `6378` 由 Kind 映射到节点上的 `30999`（`nodePort`）。集群内应用可以直接连 Service 名和 `6378`（`port`）。两种入口最后都把连接送到目标 Redis 的 `6379`（`targetPort`）。这里两个 `6378` 恰好取了相同的值，分别由 Kind 配置和 Service 配置决定。用节点端口进入的连接无需再经过一次 ClusterIP 转发。参见 [Kubernetes 的 NodePort 说明](https://kubernetes.io/docs/concepts/services-networking/service/#type-nodeport)。

**再看橙色路径**，普通 Redis Service 只筛选本实例的 Redis Pod，选择器里没有角色条件。因此它也可能把连接分到主节点。新建 TCP 连接时选定后端，同一条连接上的多条命令发给同一个 Pod。旧 `status.endpoint` 正是这个普通 Service 的地址，不能当作只读入口或可靠的写入口。

#### 集群内部还有哪些连接

| 谁发起连接 | 怎样找到对端 | 为什么这样连 |
| --- | --- | --- |
| Operator → Sentinel | 通过 Kubernetes API 列出匹配的 Pod，取列表首个 Sentinel 的 `PodIP:26379` | 蓝色虚线直接查主，绕过 `-sentinel` Service。列表首个 Pod 未必是 0 号 |
| Sentinel → Redis | 初始监控目标是 `redis-0` 的 Pod DNS 和 6379 | 按实例监控和调整角色。切主后由 Sentinel 更新监控目标 |
| Redis 副本 → 主节点 | 初始 `replicaof` 指向同一个 0 号 Pod DNS 和 6379 | 副本主动建立复制连接。图中向下的绿色箭头表示复制数据从主流向副本 |

剩下的两个 **Headless Service** 都设有 `clusterIP: None`，为各自的 StatefulSet 提供稳定的 Pod DNS 名。旧脚本通过 `-redis-headless` 定位具体的 0 号 Pod，例如 `redissentinel-sample-redis-0.redissentinel-sample-redis-headless.default.svc.cluster.local`。DNS 解析出 Pod IP 后就能直接连接。另一个 `-sentinel-headless` 提供 Sentinel Pod 名称，旧 Operator 查主时没有使用它。新版 Redis 启动脚本用这些名称逐个查询 Sentinel。

### 旧版为什么会出现两个答案

可以对照 [旧版控制器（eb17144）](https://github.com/IguoChan/redis-operator/blob/eb17144d1ee6f141337d1d2c9289cf2e2470c130/internal/controller/redissentinel_controller.go#L822-L946) 和 [旧版启动脚本](https://github.com/IguoChan/redis-operator/blob/eb17144d1ee6f141337d1d2c9289cf2e2470c130/internal/controller/config.go) 阅读。

1. **Sentinel 已经认为 2 号是主。** 此时 0 号 Pod 的 `redis-role=master` 标签可能还在，2 号仍带着 `slave` 标签。
2. **Operator 下一次调谐才同步标签。** `updateRedisRoleLabels` 取列表中的第一个 Sentinel 查主，再逐个修改 Redis Pod。资源事件也会触发调谐，正常路径还设置了 30 秒后重新入队。这个数值不能当成固定的切主耗时。
3. **同一个写入口有两个维护者。** `-redis-master` Service 已通过 `redis-role=master` 选择 Pod，Kubernetes 会据此更新后端。`reconcileRedisMasterEndpoints` 又按标签取第一个主 Pod，手写同名 Endpoints。两次观察可能处于不同时间点。图里的 Endpoints 是后端记录，业务请求不会经过这个 API 对象做转发。
4. **旧主回来时又有一次冲突。** 旧脚本每次都按序号生成配置。0 号会以主节点启动，其他节点如果也重启，就会重新指向 0 号，直到 Sentinel 再次纠正复制关系。

### 这次把哪些职责移走了

| 原实现 | 当前负责人和做法 |
| --- | --- |
| 调谐时查主、更新角色标签和 Endpoints | 应用通过 Sentinel 发现主节点。Operator 不再保存、同步主节点地址 |
| 检测到 Pod 正在删除时推迟调谐，查询失败时在调谐里等待重试 | Kubernetes 恢复 Pod，Sentinel 处理故障，Operator 由资源事件唤醒 |
| 按节点标签创建 hostPath PV | Operator 提供卷模板，StatefulSet 申请 PVC，集群存储系统负责供应和绑定 |
| 每次重启都覆盖 Sentinel 的监控目标 | Sentinel 在独立的可写 PVC 上维护自己的配置 |
| 提供固定的 HA 写入口 | 保留 Sentinel 发现入口，要求客户端支持 Sentinel 并能访问返回的 Pod 地址 |

这个取舍把应用恢复写入所需的步骤缩短了，同时改变了客户端的接入要求。如果应用只能配置一个固定的 Redis 写地址，当前 HA 模式无法直接满足它。项目没有实现额外的代理或自管 EndpointSlice。

<a id="current-network"></a>

## 2. 新版有哪些组件

![上半图展示 Operator 声明的资源，下半图展示应用向 Sentinel 问路并直接连接 Redis 的过程。](diagrams/sentinel-architecture.svg)

与[旧版通信图](#old-network)对照，重点看绿色写入路径。旧版客户端把写入发给 `-redis-master:6378`，由 Kubernetes 按角色标签找到后端。新版客户端先通过 `-sentinel:26379` 查主，再直接连接返回的 Redis Pod 地址和 `6379` 端口。切换前后，发现入口保持不变，客户端拿到的目标地址会变。

**读图时可以先遮住上半部分。** 假设所有 Pod 都在运行，只有主从角色发生变化，应用仍能通过下半部分完成重新连接。即使这时 Operator 暂时停止，Sentinel 仍可在满足仲裁和晋升条件时切主。若有人删掉了整个 StatefulSet 或 Service，就需要 Operator 恢复这些对象。

### 从一份 CR 到两组有状态的 Pod

`RedisSentinel` 这一个 CR 同时描述两组工作负载。`spec.redisReplicas: 3` 代表 **Redis 实例总数**，正常情况下是 1 主 2 副本。`spec.sentinelReplicas: 3` 表示有 3 个 Sentinel 进程。

| 资源 | Redis 组 | Sentinel 组 |
| --- | --- | --- |
| StatefulSet | `<实例>-redis`，运行数据节点 | `<实例>-sentinel`，运行监控和切主进程 |
| ConfigMap | `redis.conf` 基础配置与 `init.sh` | `sentinel.conf` 初始配置与 `init.sh` |
| 每个 Pod 的 `/data` | 一个 Redis PVC，默认 1Gi，存放 AOF 持久化数据和可写配置 | 一个 Sentinel PVC，100Mi，存放 ID、配置纪元和主节点记录 |
| Headless Service | `<实例>-redis-headless`，提供 Redis Pod 名称 | `<实例>-sentinel-headless`，让启动脚本逐个访问 Sentinel |

另外有一个普通的 `<实例>-sentinel` Service。合计 **2 个 StatefulSet、2 个 ConfigMap、3 个 Service**。默认会有 6 个 Pod 和 6 个独立 PVC。可从 [构造工作负载的代码](../internal/controller/redissentinel_controller.go) 中的 `component.service` 和 `component.statefulSet` 对照这张表。

### 为什么同一组 Sentinel 需要两个 Service

- **应用找任一可用 Sentinel**，用普通 ClusterIP Service，例如 `redissentinel-sample-sentinel.default.svc:26379`。客户端通过它发送 `SENTINEL get-master-addr-by-name mymaster`。返回的 Redis 地址才是数据连接目标。
- **启动脚本要区分每一个 Sentinel**，用 Headless Service 提供的各个 Pod DNS，例如 `redissentinel-sample-sentinel-0.redissentinel-sample-sentinel-headless.default.svc`。对同一个 ClusterIP 连续请求三次，可能三次都落在同一进程上，不能算三份独立答复。
- **Sentinel 要在 Pod IP 改变后继续定位 Redis**，使用 Redis Headless Service 提供的 Pod DNS。配置中的 `replica-announce-ip`、`sentinel announce-ip` 和 `sentinel announce-hostnames yes` 使实例以稳定主机名互相通告。

应用需要能解析并访问这些地址。只向集群外转发 26379，可能查得到地址，却连不上返回的 Redis Pod。另见 [Redis 对 Sentinel 主机名的说明](https://redis.io/docs/latest/operate/oss_and_stack/management/sentinel/)。

<a id="reconcile"></a>

## 3. Operator 每次调谐到底做什么

入口在 [RedisSentinelReconciler](../internal/controller/redissentinel_controller.go)。`SetupWithManager` 监听 RedisSentinel 自身，以及它拥有的 StatefulSet、Service 和 ConfigMap。每次收到事件，都根据当前对象重新计算期望状态。

```mermaid
flowchart TD
    A["CR 或自有资源发生变化"] --> B["读取 RedisSentinel"]
    B -->|已不存在或正在删除| C["结束本轮"]
    B -->|仍存在| D["校验规格，识别旧配置"]
    D -->|通过| E["调谐 Service 和 ConfigMap"]
    E --> F["调谐两组 StatefulSet"]
    F --> G{"两组都就绪？"}
    G -->|否| H["Pending · 记录就绪进度"]
    G -->|是| I["Ready · 写入发现地址"]
    D -->|规格不兼容| J["Error · 记录原因并返回错误"]
    E -->|失败| J
    F -->|失败| J
    classDef ready fill:#e2f6ee,stroke:#07846c,color:#064f42
    classDef pending fill:#fff4d6,stroke:#c69131,color:#754607
    classDef failure fill:#fff0e9,stroke:#bd6342,color:#822d13
    class I ready
    class H pending
    class J failure
```

这张图展示正常读取 CR 后的分支。读取 API 本身失败会直接返回错误。每次只有状态真的变化才写 `status`。`Pending` 返回后等待资源事件，错误则交给 controller-runtime 重试。调谐过程中没有连接 Redis、等待选主或定时轮询 Sentinel 的步骤。

### 用一次误操作理解幂等

假设有人把用于发现 Sentinel 的 Service 误加了 `redis-role=master` 选择条件。

1. Service 变化触发调谐。`ensureService` 恢复按应用、实例和组件匹配的选择器，保留 API Server 已经分配的 ClusterIP。
2. 调整后的 Service 可能再次触发事件。此时 `CreateOrUpdate` 比较发现资源已符合期望，第二轮无需再写。这样同一事件重复到达也不会导致持续更新。
3. 如果同名对象属于另一个 CR，`reconcileMetadata` 会检查控制器引用并拒绝接管。若已有 StatefulSet 的卷模板不兼容，`checkStatefulSet` 会报告错误，保留原卷。

可对照 [公共资源调谐逻辑](../internal/controller/resources.go) 和 [真实 API Server 上的回归测试](../internal/controller/redissentinel_controller_test.go)。[生成的 RBAC](../config/rbac/role.yaml) 也能验证职责变化，管理器不再需要直接修改 Pod、Endpoints 或创建 PV、PVC。

### Ready 能说明什么

`statefulSetReady` 逐组检查 StatefulSet 控制器是否已经观察到当前版本，实际、已就绪和已更新的副本数是否都达到期望，以及当前修订和目标修订是否一致。容器就绪探针只要求本地 `redis-cli ping` 返回 `PONG`。

因此，`Ready` 时仍要单独检查复制链路和 Sentinel 仲裁。反过来，某个副本重启时 CR 可能暂时变成 `Pending`，`status.sentinelEndpoint` 也会清空，但其余 Sentinel 和主节点仍可能在服务。业务客户端不应循环读取 CR 状态来寻找主节点。

<a id="startup"></a>

## 4. 首次启动和重启怎样用同一套逻辑

最值得看的是 [config.go](../internal/controller/config.go)。Go 函数把脚本写进 ConfigMap。执行 `init.sh` 的地方是 Pod 内的容器，时机是每次 Redis 或 Sentinel 进程启动之前。

### 刚创建时，Redis 和 Sentinel 会不会互相等

冷启动时，Redis 需要先向 Sentinel 查询，Sentinel 又要知道 Redis 的地址。关键在于，空卷初始化时 Sentinel 的配置里就有 0 号的 DNS 名。它可以先告诉启动脚本“当前记录的目标是 0 号”，此时 Redis 还不必能响应 `PING`。为此，控制器做了三件事。

1. Operator 先创建 Service 和 ConfigMap，再确保两个 StatefulSet 都存在，最后才检查就绪状态。它不会等第一组 Redis 全部就绪后才去创建 Sentinel。
2. 两组都使用 `podManagementPolicy: Parallel`，不会因为 0 号还在等查询结果就一直不创建后续 Pod。
3. 两个 Headless Service 都设置了 `publishNotReadyAddresses: true`，允许 Pod 在就绪探针通过前就获得可解析的 DNS 记录。**已能解析地址与已经能处理请求是两个条件。** 面向应用的普通 Sentinel Service 仍只选择就绪的后端。

相关机制见 [Kubernetes Pod DNS](https://kubernetes.io/docs/concepts/services-networking/dns-pod-service/) 和 [StatefulSet 并行管理策略](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/#parallel-pod-management)。

### 为什么 Sentinel 保留配置，Redis 每次却重建配置

```mermaid
flowchart LR
    subgraph SentinelBoot["Sentinel 启动"]
        direction TB
        A["挂载自己的 PVC"] --> B{"已有配置文件？"}
        B -->|没有| C["初始化监控目标 redis-0"]
        B -->|已有| D["复用已持久化的记录"]
        C --> E["启动 Sentinel"]
        D --> E
    end
    subgraph RedisBoot["Redis 启动"]
        direction TB
        F["并发查询各 Sentinel"] --> H{"过半答复一致且有效？"}
        H -->|否| I["等待 2 秒"]
        I --> F
        H -->|是| J["重建 redis.conf"]
        J --> K{"主节点是自己？"}
        K -->|是| L["以主节点启动"]
        K -->|否| M["写入 replicaof 后启动副本"]
    end
    SentinelBoot -.提供主地址.-> RedisBoot
    classDef sentinel fill:#f1ecfc,stroke:#8c6ccb,color:#432482
    classDef redis fill:#e2f6ee,stroke:#07846c,color:#064f42
    class A,B,C,D,E sentinel
    class F,J,K,L,M redis
```

- `sentinelConfigData` 生成的脚本仅在 `/data/sentinel.conf` 不存在时复制模板。之后 Sentinel 会把切主结果写回这个文件，重启时继续使用。**0 号只在空白 Sentinel 配置里作为初始监控目标。**
- `redisConfigData` 生成的脚本每次都先查主。得到可接受的答复后才重新生成 `/data/redis.conf`，写入自己的通告地址，并在需要时追加 `replicaof`。这一步更新的是配置文件，Redis 数据仍放在原来的 PVC 上。
- 配置就绪后，脚本通过 `exec redis-server` 启动 Redis。后续切主由 Sentinel 通过 Redis 协议完成，脚本不会常驻查询。

### 亲手推演 0 号 Pod 的启动判断

启动脚本给每个查询设置 3 秒超时。只接受本实例预期的 Redis Pod DNS 与 `6379` 端口的精确组合，每个 Sentinel 每轮最多计一次。门槛按**配置的 Sentinel 总数**计算，3 个需要 2 个一致，5 个需要 3 个一致。超时不会降低门槛。

| 场景 | Sentinel 0 | Sentinel 1 | Sentinel 2 | redis-0 的动作 |
| --- | --- | --- | --- | --- |
| 首次部署 | 0 号 | 0 号 | 0 号 | 不配置上游，以主节点启动 |
| 切主后重启 | 0 号 | 2 号 | 2 号 | 写入指向 2 号的 `replicaof`，以副本启动 |
| 一个 Sentinel 失联 | 超时 | 2 号 | 2 号 | 仍可确定上游为 2 号 |
| 记录分歧 | 0 号 | 2 号 | 超时 | 没有多数，等待后重查 |
| 返回组外地址 | 0 号 | 其他实例 | 其他实例 | 丢弃非法答复，等待后重查 |

以第二行为例，`redis-0` 启动时会在自己的 `/data/redis.conf` 追加这一行。

```text
replicaof redissentinel-sample-redis-2.redissentinel-sample-redis-headless.default.svc 6379
```

如果收到相同答复的是 `redis-2`，它发现目标地址正是自己，重建配置时就不会写入这一行。同一份脚本既能让旧主作为副本回归，也能让新主按当前身份重启。

**这里的多数检查是项目的启动策略。** 它只能降低采用单个过期答复的风险，没有验证纪元新旧，也无法证明多数记录一定正确。若多数 Sentinel 的持久卷丢失，新卷可能一致指向初始的 0 号。此时需要人工核对数据并恢复 Sentinel 配置。

<a id="failover"></a>

## 5. 从 0 号宕机到应用恢复写入

下面假设故障持续到 Sentinel 完成切换，0 号随后才恢复。先看三个 Pod 在每个阶段的角色。

| 时刻 | redis-0 | redis-1 | redis-2 | 客户端写入目标 |
| --- | --- | --- | --- | --- |
| 初始复制稳定 | 主 | 跟随 0 号 | 跟随 0 号 | 0 号 |
| 0 号故障，切换尚未完成 | 离线 | 等待上游 | 等待上游 | 暂无已确认的新主 |
| 2 号晋升，1 号已切换上游 | 离线 | 跟随 2 号 | 主 | 重新发现并确认 2 号 |
| 0 号恢复且同步完成 | 跟随 2 号 | 跟随 2 号 | 主 | 仍是 2 号 |

图中把多个 Sentinel 合并为一列，复制调整和客户端重连可能并行。

```mermaid
sequenceDiagram
    participant C as 应用客户端
    participant S as Sentinel 组
    participant A as redis-0
    participant B as redis-1
    participant D as redis-2
    C->>A: SET，原连接写入 0 号
    Note over C,A: 0 号故障，旧连接失效
    S->>S: 判断主节点下线，选出执行切换的 Sentinel
    S->>D: 提升 2 号为主节点
    S->>B: 改为复制 2 号
    Note over S,D: 各 Sentinel 更新主节点记录并持久化
    C->>S: 重新查询 mymaster
    S-->>C: 返回 2 号的主机名和 6379
    C->>D: 新建连接，执行 ROLE
    D-->>C: master
    C->>D: 发送后续写入
    Note over S,A: Kubernetes 重建 0 号 Pod
    A->>S: 启动脚本分别查主
    S-->>A: 多数答复指向 2 号
    A->>D: 以副本身份连接 2 号，开始同步
```

图中没有 Operator 的消息。即使 Pod 的就绪变化触发了 `Reconcile`，客户端也无需等 CR 回到 `Ready`。如果 0 号恢复得很快，Sentinel 可能还没判定它下线，所以单纯删除 Pod 不一定能复现切主。[README 的演练](../README.md#在测试集群演练切主) 使用主动切主，方便单独观察角色变化和旧主恢复。

### 三个容易混淆的判断

| 发生的时间 | 谁做决定 | 具体判断 |
| --- | --- | --- |
| Redis 运行期间出现故障 | Sentinel 组 | 达到配置的 `quorum` 才能判定客观下线，实际执行切主还需要多数授权。详见 [Sentinel 的故障检测与选举](https://redis.io/docs/latest/operate/oss_and_stack/management/sentinel/) |
| Redis 进程启动前 | 本项目的 `init.sh` | 从多个已有记录里确认当前主地址。没有多数就等待，不向任何节点发起晋升命令 |
| 应用建连或断线重连 | 支持 Sentinel 的客户端 | 发现主地址、连接目标并用 `ROLE` 校验。查询失败或角色不符就重新发现。详见 [Sentinel 客户端规范](https://redis.io/docs/latest/develop/reference/sentinel-clients/) |

图中的客户端逻辑是对接要求，仓库没有实现应用端连接池。建立连接后，每次 `SET` 都可以直接发往 Redis。已经建立的 TCP 连接无法平移到新主，断线时如果没有收到上一条写操作的确认，需要应用判断能否安全重试。例如直接重放 `INCR` 可能导致重复计数。异步复制也意味着故障时仍有丢写窗口。

## 6. 存储、单机模式和升级限制

### 存储路径怎样改变了

```mermaid
flowchart LR
    A["旧版 · Operator"] --> B["手工创建 hostPath PV"]
    B --> C["固定节点标签与宿主机目录"]
    D["新版 · Operator"] --> E["声明卷模板"]
    E --> F["StatefulSet 申请 PVC"]
    F --> G["集群供应或绑定 PV"]
    classDef legacy fill:#fff0e9,stroke:#bd6342,color:#822d13
    classDef modern fill:#e2f6ee,stroke:#07846c,color:#064f42
    class A,B,C legacy
    class D,E,F,G modern
```

旧版虽创建了 Sentinel PV，Sentinel StatefulSet 却没有使用相应的卷申请模板，启动脚本还会覆盖 `/data/sentinel.conf`。现在每个 Sentinel 的配置有独立的持久卷。两种模式的 `spec.storage.size` 都是每个 Redis PVC 的容量，省略 `storageClassName` 使用集群默认类，显式设为空字符串则请求无存储类的卷。集群需要有可匹配的 PV 或可用的[动态供应器](https://kubernetes.io/docs/concepts/storage/dynamic-provisioning/)。

### 单机和 HA 的访问方式

| 项目 | 单机 `Redis` | 高可用 `RedisSentinel` |
| --- | --- | --- |
| 入口 | `<实例>-svc`，保留 NodePort，默认 31000 | `<实例>-sentinel`，集群内查询端口 26379 |
| 状态地址 | `status.endpoint` 是 Redis Service DNS 和 6379 | `status.sentinelEndpoint` 是发现地址，主节点地址由客户端查询 |
| 异常恢复 | StatefulSet 恢复同一个 Redis 实例 | Sentinel 可以晋升现有副本，StatefulSet 同时负责恢复缺失的 Pod |
| 监控和扩容 | 可选 Exporter，固定一个 Redis | Redis 总数允许在 3 到 7 之间增加，禁止直接缩容，Sentinel 数量创建后固定 |

[单机控制器](../internal/controller/redis_controller.go) 和 HA 控制器共用 Service、卷模板和就绪判断逻辑。单机没有切主需求，保留固定入口。HA 直接缩容可能移除当前主节点，变更 Sentinel 数量还涉及持久配置中的仲裁门槛，所以 [Webhook](../api/v1/redissentinel_webhook.go) 限制了这两类更新。

**升级前先迁移客户端和数据。** 旧版 HA 的 `masterNodePort`、`nodePort`、`sentinelNodePort` 和两种模式的 `storage.hostPath` 仅保留用于识别旧规格。新建时填入旧值会被拒绝，存量旧对象由控制器报告 `Error`，旧主 Service 的角色标签不再维护。卷模板不支持原地变更。请先在隔离环境验证备份和恢复，用新名称部署，停写、完成最终同步、校验数据后再切换客户端，确认无流量后再下线旧资源。避免在仍依赖旧写入口时直接升级控制器。

## 7. 从图走到代码和测试

| 想验证的行为 | 建议阅读的位置 | 仓库内的验证 |
| --- | --- | --- |
| 切主后 0 号以副本启动，查询无多数时等待 | [`redisConfigData`](../internal/controller/config.go) | [`TestRedisStartupDiscovery`](../internal/controller/config_test.go) 用脚本命令替身模拟不同答复 |
| Sentinel 重启沿用已有配置 | [`sentinelConfigData`](../internal/controller/config.go) | [`TestSentinelStartupPersistsState`](../internal/controller/config_test.go) 比较重启前后的配置 |
| 三个 Service、两组 StatefulSet 与六份卷申请的来源 | [`reconcileResources`](../internal/controller/redissentinel_controller.go) | [`TestSentinelInfrastructure`](../internal/controller/redissentinel_controller_test.go) 检查模板、Service 和状态变化 |
| 第二次调谐不重复写入 | [`ensureService` 和 `ensureStatefulSet`](../internal/controller/resources.go) | [控制器 envtest](../internal/controller/redissentinel_controller_test.go) 在 API Server 上模拟选择器漂移 |
| 旧配置和危险的更新被拒绝 | [HA 准入校验](../api/v1/redissentinel_webhook.go) | [Webhook envtest](../api/v1/webhook_integration_test.go) 验证默认值、旧字段和缩容限制 |

可以用 `go test ./internal/controller -run 'TestRedisStartupDiscovery|TestSentinelStartupPersistsState' -v` 先看启动分支，再用 `make test` 运行包含 envtest 的完整测试。envtest 验证 Kubernetes API 行为，实际复制、切主、DNS 和卷绑定需要在运行中的环境分别检查。
