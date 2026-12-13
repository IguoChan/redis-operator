## 4. 重构 —— 那个 6378 端口还有必要么？

写到上面的时候，我给自己留了一个问题。发生 failover 之后，`redis-role` 这个标签总要过一会儿才能转移到新的主节点上。当时想着，有空了再把这段代码优化一下。

后来还真回去改了，最后把这段代码删了，顺带把 `6378` 这个端口也删了（哈哈）。

大家可以翻回去看一下第 0 节的第一张图。图里的客户端先问 Sentinel 主节点在哪儿，拿到地址后，再去连接 Redis。结果到了第 3 节，我验证写入用的却是这么一条命令。

```text
127.0.0.1:6378> set key2 hello1
OK
```

这里我可一次 Sentinel 都没问过。那谁替我问了呢？

### 4.1 为了让客户端少问一句

当初的想法很简单，我在本机上起一个 `redis-cli`，连上 `6378` 就可以写。至于现在是哪个节点在提供写服务，交给 Operator 去处理好了。

还是拿上面的例子来说，假设 `redis-0` 挂了，Sentinel 已经把 `redis-2` 提升为了主节点，Pod 的标签也同步好了。我们顺着图里的绿线走一遍，看看刚才那条 `set key2 hello1` 是怎么到达 `redis-2` 的。

![旧版架构。本机的三个端口各自对应一条连接，Operator 直接向 Sentinel Pod 查主。](diagrams/sentinel-architecture-old.svg)

图里紫色、绿色和橙色这三条横线，分别对应第 3 节里开的三个 `redis-cli` 连接。我用 `6378` 写数据，走绿线就行了。那刚才说的查主在哪儿呢？看上面那条**蓝色虚线**，从 Operator 直接连到了 Sentinel Pod。

看一下[当时的实现](https://github.com/IguoChan/redis-operator/blob/eb17144d1ee6f141337d1d2c9289cf2e2470c130/internal/controller/redissentinel_controller.go#L822-L946)，`updateRedisRoleLabels` 取到列表里第一个 Sentinel Pod 的 IP，查出主节点，再挨个修改 Redis Pod 上的标签。写入用的 Service 通过 `redis-role=master` 筛选后端。我还写了一个 `reconcileRedisMasterEndpoints`，自己又去维护了一遍同名的 Endpoints。

这样一来，**Sentinel 已经切完主了，连上 6378 的新连接却可能还到不了新主。** 哪怕我把查询间隔从 30 秒改成 1 秒，后面这些步骤还是要走。至于已经连在 `redis-0` 上的那条 TCP 连接，改了 Service 的后端，它也不会自己搬到 `redis-2` 上去。

顺带纠正一下第 2 节图里的一个细节。原来的 `6379` 端口对应的 Service 只筛选了 Redis Pod，没筛选主从角色。所以第 3 节里有时连到这个端口也能写，原因很简单，这次连接恰好分到了主节点。

### 4.2 去掉 6378 之后，客户端怎么写？

我们照着文章开头那张图，再走一遍。还是假设主节点已经切到了 `redis-2`，这次把客户端放进集群里。

![新版架构。客户端通过 Sentinel Service 查主，拿到 Pod 域名后直连 redis-2 写入。](diagrams/sentinel-architecture.svg)

把两张图里的绿线对照一下。原来中间有个 `-redis-master` Service，现在客户端拿到地址就能直连 `redis-2:6379` 了。再看紫色的线，原来我拿它单独验证 Sentinel 是否正常，现在客户端建立连接时就会用到它。

看到这里估计有人会问，那我每次 `set` 之前都得先查一下 Sentinel 么？

建立连接的时候查一次，连上目标 Redis 后用 `ROLE` 确认它是主节点。后面这条连接上的 `get`、`set` 都直接发给 Redis。等需要重连了，再重新查主。这部分可以交给[支持 Sentinel 的客户端](https://redis.io/docs/latest/develop/reference/sentinel-clients/)处理。

这次我把 `redis-cli` 放到了 Kind 集群里面。下面是自动切主后，在 `redis-ha` 这个命名空间里查到的结果。

```shell
$ redis-cli --raw -h redissentinel-sample-sentinel -p 26379 \
    SENTINEL get-master-addr-by-name mymaster
redissentinel-sample-redis-2.redissentinel-sample-redis-headless.redis-ha.svc
6379
```

以前我在本机上验证，觉得多暴露一个端口就行了。现在看看第一行返回值就明白了，即便把 `26379` 转发到 Mac 上，本机拿到这个域名，通常也解析不了，更别说去连它的 `6379` 了。所以这次的前提也很明确，客户端得支持 Sentinel 和主机名，还得能访问这些 Pod。

### 4.3 为什么还要给 Sentinel 建两个 Service？

客户端的问题解决了，还剩下一个我之前忽略了的问题。假如现在把 `redis-0` 这个 Pod 重新拉起来，它该跟谁同步数据？

[原来的启动脚本](https://github.com/IguoChan/redis-operator/blob/eb17144d1ee6f141337d1d2c9289cf2e2470c130/internal/controller/config.go#L40-L58)会从 `HOSTNAME` 里取出最后的序号。取到 0 就以主节点启动，其余节点都去复制 0 号。可我们刚刚才把 2 号提升为主节点呀。StatefulSet 把 `redis-0` 这个名字保留得很好，问题出在我顺手把它的角色也写死了。

所以，去掉了 Operator 里的查主逻辑之后，我又在 Redis 的启动脚本里加了一次查主。原来的 5 个 Service 里，去掉了主节点写入口和普通 Redis 入口，把 Sentinel 入口改成集群内访问，剩下这 3 个。为了方便阅读，下面省略实例名前缀。

| Service | 类型 | 谁在用 |
| --- | --- | --- |
| `sentinel` | ClusterIP | 客户端想找一个可用的 Sentinel 问主节点地址 |
| `sentinel-headless` | Headless | Redis 启动时要分别询问 `sentinel-0`、`sentinel-1`、`sentinel-2` |
| `redis-headless` | Headless | Sentinel、客户端和从节点需要按名字找到某个具体的 Redis Pod |

为什么启动脚本不直接连三次 `sentinel:26379` 呢？因为三次连接都有可能落在同一个 Sentinel 上。这个例子里，我希望三个不同的 Sentinel 中至少有两个告诉我同一个地址。脚本会逐个核对返回的主机名和端口，得不到多数一致的答复时就继续等。这是我给启动脚本加的一道检查，选主仍然由 Sentinel 完成。

那第一次启动的时候，Redis 在等 Sentinel，Sentinel 又要监控 Redis，两边会不会互相等？

这里我只在 **Sentinel 的卷里还没有配置文件时**，把 `redis-0` 写成初始监控目标。两组 StatefulSet 都采用 `Parallel`，两个 Headless Service 都打开了 [`publishNotReadyAddresses`](https://kubernetes.io/docs/concepts/services-networking/dns-pod-service/#pods)。这样，Pod 在就绪之前就可以有 DNS 记录，Sentinel 也能先告诉 Redis 它当前记录的主节点是谁。

之后 Sentinel 会把切主结果写回自己 PVC 上的 `/data/sentinel.conf`。Redis 每次启动则根据这次查到的结果生成配置。确定了 `master` 以后，脚本里决定主从关系的代码就剩下面这几行。

```sh
if [ "$master" != "$self" ]; then
    echo "replicaof $master $redis_port" >> /data/redis.conf
fi
exec redis-server /data/redis.conf
```

至于第 1 节里我纠结的节点标签和 `/data` 目录，这次也一起改了。Operator 给两个 StatefulSet 配好卷申请模板，Kind 里的 `standard` 存储类负责动态供应。三个 Redis 各用一个 1Gi 的卷，三个 Sentinel 也各有一个 100Mi 的卷。

把两版放到一起看，起点是一样的，Sentinel 都已经选好了 `redis-2`。往下看有两个问题，**客户端下一次写入要等谁？老的主节点 `redis-0` 重新启动后，又会跟谁同步？**

![同一次切主的新旧实现对比。左侧等写入 Service 更新，右侧重新查主。最下面一行对比旧主重启后的行为。](diagrams/failover-comparison.svg)

### 4.4 再验证一次 failover

上面那次我是直接删了主节点的 Pod。如果 Pod 恢复得太快，Sentinel 可能还没来得及判定它下线。这次我在迁入原有数据之前，先往新的测试实例里写了一个值 `before`，在同一条连接上执行 [`WAIT 2 5000`](https://redis.io/docs/latest/commands/wait/)，确认两个从节点都应答了，再用 [`CLIENT PAUSE 30000 ALL`](https://redis.io/docs/latest/commands/client-pause/) 让主节点暂停处理客户端命令 30 秒。这一步只在没有业务流量的测试实例上做。

下面是 `sentinel-1` 的日志节选，时间为 UTC，省略了域名后缀和部分字段。

```text
06:09:00.591  +sdown           redis-0
06:09:00.650  +odown           redis-0  #quorum 2/2
06:09:00.713  +elected-leader
06:09:02.772  +switch-master   mymaster redis-0 6379 redis-2 6379
```

从发出暂停命令到这个哨兵记录 `+switch-master`，这次大约过了 9 秒。这里量到的是一次实验里哨兵记录切主的时间，客户端何时恢复写入还取决于它的超时和重连策略。

重新查主，连上 `redis-2`，刚刚写的 `before` 还在。等 `redis-0` 恢复并完成同步，我又往新主写了一个 `after`。这时候才做了我最想验证的那一步，**把已经降为从节点的 redis-0 删掉，让 StatefulSet 再拉一个起来。**

等它重新连上主节点后，查看 `INFO replication`。

```text
role:slave
master_host:redissentinel-sample-redis-2.redissentinel-sample-redis-headless.redis-ha.svc
master_port:6379
master_link_status:up
master_sync_in_progress:0
```

这个 Pod 的 IP 已经换了，名字还是 `redis-0`，跟着的却是 `redis-2`，也能读到 `after`。我又重建了 `sentinel-1`，前后两次 `SENTINEL MYID` 的结果一致，查到的主节点也仍然是 2 号。

这里还有个小插曲。Pod 已经 Ready 了，通过原来的域名去连却一度超时。我们的探针只在容器里执行了一次 `PING`，它能通，并不能说明另一个 Pod 已经能通过 DNS 连过来，更不能说明主从复制已经完成。这也是为什么这次我多看了上面几行输出。

等这几项都验证完了，我才把原来 Kind 集群里的数据迁过来。新旧实例分别放在两个命名空间，避免同名的 StatefulSet 挂回旧 PVC。旧主暂停写入后，我把原来的 4 个键在新主和两个从节点上逐一核对了一遍，确认键、值和过期时间都一致，才下掉旧实例。

回头再看第 3 节末尾留下的两个问题，长连接断了依旧要重连，只不过这次客户端知道该找谁重新问路了。至于那个总是慢半拍的 `redis-role` 标签，整个过程中已经没人需要等它了。
