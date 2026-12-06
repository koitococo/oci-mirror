# 内网 Registry Mirror：架构与手工验收

## 实现边界

```text
客户端 → HTTPS 入口 → Mirror → 私有 Registry 后端（Zot 或 Distribution）
           └── 可选签发端   └── 可信本地缺失 → Mirror 缓存或 HTTPS 上游
```

### 下游认证与可信本地缺失

Mirror 通过 `-backend` 连接受信任的私有 Registry HTTP/HTTPS origin；非回环连接应使用 HTTPS。正常 `/v2/` 探测和具体资源请求都由反向代理转发，保留客户端 `Authorization` 和后端认证挑战。Mirror 不读后端认证配置、密码文件、JWT 证书或 issuer，不执行独立的启动鉴权探测；即使 `/v2/` 成功，也不代表对某个仓库有 `pull` 权限。

后端须先按原始仓库及操作鉴权，再查找本地存储；不得把未授权、权限隐藏或故障伪装成类型化缺失。不要在后端启用 Distribution proxy、Zot Sync 等代理缓存或远端同步来承担本地优先覆盖。Mirror 不重写 `Location`；Distribution 应设 `http.relativeurls: true` 或在 `http.host` 配置客户端可达的入口 URL。

Zot 的 HTTP Basic 可由 `http.auth.htpasswd.path` 与可选的 `http.accessControl` 配置；传统 Bearer JWT 则在 Zot 中设置 `http.auth.bearer`，Nginx 可将 `/auth` 转给 docker-auth，示例见 [README](../README.md#本机启动)。后端和签发端按原始仓库名授权，包括本地短名。Zot v2.1.15 曾接受同一签发密钥签出的错误 audience token，且不强制 issuer。生产应选用 Zot Basic 或经独立验证能正确执行 JWT 签名、声明与资源 scope 检查的后端（例如按部署验证过的 Distribution Token Auth）。旧版 Mirror 的 JWT 检查不再提供独立保证。

回退只信任与原请求相符的 Registry JSON `404`（`NAME_UNKNOWN`、`MANIFEST_UNKNOWN` 或 `BLOB_UNKNOWN`）；裸 `404`、不匹配的错误、鉴权挑战与后端故障均不触发回退。GET 先原样发给后端；Manifest GET 的 `NAME_UNKNOWN` 用同资源 HEAD 的 `404` 佐证，因为 Zot v2.1.15 的坏仓库布局在 GET 上也会返回此错误，但 HEAD 返回 `500`。初始 Manifest HEAD 的 `404` 没有响应体，用同资源 GET 验证类型化 `404`。探测不一致则保留首次响应；探测不是原子快照，不能与并发 Push 串行化。Blob HEAD 从不回退。

### 上游认证与出站策略

确认可信本地缺失后始终可按策略回退，短名自动归一到 Docker Hub。`-deny-registry` 优先于 `-allow-registry`；allow 为空时允许所有未被 deny 的逻辑 Registry（包括 Docker Hub），非空时仅允许列出的 Registry。回源默认匿名，可用[显式认证文件](../README.md#可选上游认证)配置拉取凭据。无论是否使用凭据，回源只用 HTTPS/443，以系统 CA 校验证书，并校验实际拨号地址。默认拒绝解析到非公网地址的主机。仅在受控私有部署且使用受管理 DNS 时，操作者才应按确切 FQDN 显式配置 `-private-dns-host`（例如 `r.ltkk.run`）。可重复配置；不匹配父域或通配符，Registry、Bearer realm 和重定向目标分别检查。此例外只允许相应 DNS 返回的 RFC 1918 / IPv6 ULA 地址，不允许直接使用私网 IP 字面量，也不放行回环、链路本地或元数据目的地。是否加入名单是独立于公开 DNS 或证书签发的管理决策；有效证书不能代替出站授权。

上游 Registry 请求复用同一 HTTP Transport 和连接池。鉴权上下文以 Registry API 主机与规范化仓库的 `pull` scope 为键，不跨仓库共享 token；下游身份、缓存归属和后端路由继续使用原始仓库名。一个上游 Registry 的令牌桶计量注册表探测、令牌请求及重定向后的 CDN 请求；缓存命中不消耗出站额度。

上游凭据轮换推荐按 [README 的轮换步骤](../README.md#可选上游认证)在同一目录原子替换文件。默认用 `SIGHUP` 手动重载；Linux 上同时配置 `-upstream-authfile` 和 `-upstream-authfile-watch=true` 时，Mirror 监听父目录中目标文件的原子替换和关闭写入事件，无需发信号，也不轮询。启动时无法建立监听或在非 Linux 上启用都会报错退出。Compose 应挂载父目录而不是单个文件；不要替换或移动父目录本身，否则监听失效并告警。无论是否启用监听，手动 `SIGHUP` 始终可用。

重载成功后，后续回源重新协商认证，在途请求可继续使用旧会话，Registry 令牌桶与持久缓存不重置；读取或顶层解析失败时继续使用最后一次有效的凭据快照。清空凭据须重载有效的 `{"auths":{}}`，不要删除文件。

| 参数 | 默认 | 含义 |
| --- | --- | --- |
| `-upstream-registries` | 128 | 进程内最多跟踪的上游 Registry 数 |
| `-upstream-scopes-per-registry` | 64 | 单一 Registry 最多复用的仓库 pull scope 数 |
| `-upstream-requests-per-second` | 16 | 每个 Registry 的出站 HTTP 令牌补充速率 |
| `-upstream-request-burst` | 16 | 每个 Registry 的出站 HTTP 突发额度 |

| 规格 | PoC 的行为 |
| --- | --- |
| [0002](../.omp/specs/0002-mirror-zot-overlay.md) §2：本地优先 | Manifest `GET`/`HEAD` 与 Blob `GET`（含 `Range`）先用原方法访问后端；只有符合策略的可信本地缺失才回退。缓存不能跳过后端。Blob `HEAD`、上传、会话、mount、PUT、DELETE 和发现接口仍走后端。 |
| 0002 §3：同名覆盖 | 新 Push 提交后，下一次 Tag 读取优先返回后端版本；按公网旧 digest 读取不转成 Tag 查找。删除本地 Tag 后恢复 Mirror 正常回退，不建立屏蔽记录。 |
| 0002 §1、§4、[0001](../.omp/specs/0001-lazy-mirror.md) §3、§6：回源 | 用 [Distribution reference](https://pkg.go.dev/github.com/distribution/reference#ParseNormalizedNamed) 规范化上游。Docker Hub 短名自动映射，官方镜像补 `library/`，并访问 `registry-1.docker.io`。逻辑 Registry 的 deny 优先于 allow；这些规则不代替 realm/CDN 的 TLS 与拨号地址校验。Mirror 用 go-containerregistry 完成上游认证，不用客户端入站凭据回源。 |
| 0001 §2.1、§4：Manifest | 按请求独立获取原始 Manifest，不拉取 config、层或 Index 的子 Manifest。支持 OCI Image Manifest / Image Index 与 Docker schema 2 Manifest / Manifest List。Tag 和 digest 绑定持久化；默认关闭 TTL，已缓存的 Tag 不随公网更新而刷新。 |
| 0002 §5、0001 §2.2：Blob | 一次冷读只下载目标 digest，并发读者共用同一个生产者。可信长度的完整冷 GET 可以读取正在写入的暂存前缀；末尾至少一字节在验证和发布后发送。冷 Range 等整块校验发布后才从正式缓存返回 `206` 或 `416`。 |

冷获取和过期刷新的 Manifest 限于 4 MiB、30 秒。Blob 回源默认不设独立的单 Blob 字节上限或总时限，但仍受缓存、暂存配额和最低下载速度约束。缓存了 Manifest 不等于所有依赖都已离线可读。

规范化不改变后端仓库、鉴权 scope 或覆盖 Tag。缓存同时按下游原仓库名和规范化上游来源隔离；`alpine`、`library/alpine`、`docker.io/library/alpine` 即使同指一个上游，也各自持有缓存。Tag 省略时由 OCI 客户端请求 `latest`；协议层仍要求有效 Tag 或 SHA-256 digest。

改动入口：[`main.go`](../cmd/oci-mirror/main.go) 处理后端转发和回退；[`resolver.go`](../cmd/oci-mirror/resolver.go) 负责引用规范化和回退策略；[`upstream.go`](../cmd/oci-mirror/upstream.go) 负责上游请求与出站策略，[`upstreampool.go`](../cmd/oci-mirror/upstreampool.go) 管理鉴权上下文和匿名回退；[`cache.go`](../cmd/oci-mirror/cache.go) 负责 Manifest 缓存、Blob 下载和校验发布；[`blobstream.go`](../cmd/oci-mirror/blobstream.go) 负责并发读者的暂存出流和响应中止。

### 持久缓存与配额

`-cache-dir` 必填。每个 Mirror 进程使用一个专用的本地持久目录，不与其他进程共享。`<cache-dir>/mirror-v1/catalog.sqlite` 使用 SQLite WAL 与 `synchronous=FULL`，记录不可变的原始 Manifest 字节、上游来源与下游仓库、Tag 和 digest 绑定、Blob 描述符长度及已发布的 Blob 记录。`mirror-v1/staging/` 存放下载中的临时文件，`mirror-v1/blobs/` 存放已校验发布的 Blob。

重启恢复 Manifest 绑定、可用的新鲜度标记与已发布的 Blob，清理中断的暂存文件及孤立 Blob 文件（不受 Blob TTL 约束），并按下文的软水位尽力回收 Blob，不修剪 Manifest 记录。已初始化的缓存丢失目录数据库时启动失败，不会静默创建新库。旧布局在 `mirror-v1/` 旁的缓存文件不会被读取、迁移或删除。

字节参数传十进制整数。TTL、Blob 软水位和单 Blob 大小上限接受 `0`，其余配额参数须为正数。

| 参数 | 默认 | 计量对象 |
| --- | ---: | --- |
| `-cache-manifest-ttl` | `0` | Manifest 缓存有效期（Go duration，如 `30m`）；`0` 关闭，负值报错 |
| `-cache-manifest-bytes` | 64 MiB | 保留的原始 Manifest 字节 |
| `-cache-manifest-entries` | 10000 | digest 记录与 Tag 绑定合计 |
| `-cache-blob-bytes` | 16 GiB | 已发布 Blob 载荷字节硬限额 |
| `-cache-blob-entries` | 10000 | 已发布 Blob 记录数硬限额 |
| `-cache-blob-soft-bytes` | `0` | Blob 载荷字节回收目标；`0` 等于对应硬限额 |
| `-cache-blob-soft-entries` | `0` | Blob 记录数回收目标；`0` 等于对应硬限额 |
| `-cache-blob-ttl` | `0` | Blob 发布后的防淘汰期（Go duration，如 `30m`）；`0` 不保护，负值报错 |
| `-cache-blob-max-bytes` | `0` | 单个回源 Blob 的字节上限；`0` 不设独立上限 |
| `-cache-blob-download-timeout` | `0` | 单次 Blob 回源总时限（Go duration，如 `30m`）；`0` 不限 |
| `-cache-blob-min-bytes-per-second` | `10240`（10 KiB/s） | 回源下载每个完整 1 分钟窗口的最低平均字节/秒；`0` 关闭 |
| `-cache-staging-bytes` | 8 GiB | 全局 Blob 暂存预留 |
| `-cache-upstream-staging-bytes` | 4 GiB | 每个逻辑 Registry 的 Blob 暂存预留 |
| `-cache-fetches` | 4 | 全局并行回源请求（含 Manifest 刷新） |
| `-cache-upstream-fetches` | 2 | 每个逻辑 Registry 的并行回源请求（含 Manifest 刷新） |

例如，以下参数将 Blob 的字节软水位设为 6 GiB、硬限额设为 8 GiB，记录数软硬限额均为 5000，并设置 30 分钟的防淘汰期。专用目录须由运维人员准备且运行用户可写：

```text
-cache-dir /var/lib/oci-mirror/cache -cache-blob-bytes 8589934592 -cache-blob-entries 5000 -cache-blob-soft-bytes 6442450944 -cache-blob-ttl 30m
```

并发槽由需要回源的 Manifest（包括刷新）和冷 Blob 请求共用；每上游配额按逻辑 Registry 计量，Docker Hub 别名共用配额，但不同 Registry 的小请求可在全局额度内并发。Blob 写入暂存前按已知预期长度预留空间，长度未知时按有上限的单对象额度预留。已知长度超出配额或剩余配额不足返回 `507`，回源槽用尽返回 `503`，目录中已有 Blob 发布记录但文件缺失或长度不符返回 `500`。

Manifest 记录不淘汰；Tag 刷新不会删除旧 digest，旧记录仍计入配额，额度不足时新增 digest 或绑定返回 `507`。Blob 载荷字节预算不含 SQLite 元数据、WAL、新鲜度标记、暂存和旧布局文件；这些参数不是物理磁盘用量的硬上限。需要硬上限时另设文件系统配额，并为这些额外开销留出空间。

#### Blob TTL 与软水位

`-cache-blob-ttl` 从已发布 Blob 文件的 `stat` `ctime`（inode 变更时间）起算。读命中不续期，重启不重置。到期只使 Blob 有资格参与淘汰，不会主动删除。每项软水位均不得为负或超过对应硬限额；`0` 分别继承对应硬限额。

启动和新 Blob 发布时，Mirror 按近似 LRU 尽力回收到两个软水位，跳过正在读取和仍受 TTL 保护的 Blob；最近访问时间按一秒粒度更新。没有定时回收；若未达目标，下次启动或发布时再尝试。

即使未达软水位，只要加入新 Blob 后仍在两个硬限额内，就允许发布。清理可回收项后仍会超过任一硬限额时，不会破坏保护来腾出空间，而是拒绝新发布：未提前出流的请求返回配额错误 `507`，已提前出流的响应截断。调低硬限额后，启动时若因 TTL 保护仍超额，Mirror 仍可启动并读取旧 Blob，但会拒绝仍会超出硬限额的新发布。上述策略不影响暂存、孤立文件的启动清理或 Manifest 缓存。

#### Manifest TTL

启用时，`<cache-dir>/mirror-v1/manifest-freshness/` 保存新鲜度标记，按原下游仓库、规范化上游来源及 Tag 或 digest 引用隔离。Mirror 读取文件系统 `stat` 的 `ctime`（inode 变更时间）作为最近成功回源时间；命中不续期，重启不重置期限。已有缓存记录若无标记，启用 TTL 后首次访问即回源。

Manifest `GET` 和 `HEAD` 都先查 Zot。仅在确认 Zot 缺失且允许回退后，Mirror 才检查该引用的新鲜度；过期请求走现有回源流程，失败不返回旧 Manifest。按 Tag 成功回源会更新 Tag 指向，并刷新该 Tag 和返回 digest 的标记；按 digest 成功回源只刷新该 digest，不续期任何 Tag。关闭 TTL 后忽略新鲜度，固定当前已保存的 Tag 绑定；不改变 Blob 策略。

可用短 TTL 和受控上游验收：缓存 Tag → A 后让上游改为 B；期限内应仍返回 A，命中不延长有效期；过期后，若回源成功应返回 B，若回源失败则不应返回 A。另按 digest 验证过期会回源、刷新 digest 不续期 Tag，以及旧 digest 保留并占用配额、加入新 digest 超限返回 `507`。Zot 同名 Tag 存在时应始终优先。

保持 TTL 为 `0` 可复用本文的同名覆盖 smoke 流程；其删除覆盖后的字节比较要求返回原来缓存的公网 Tag。

### 持久缓存历史实测

以下是默认关闭 TTL 时的历史结果。在保留的 Zot 和 docker-auth 上，用专用缓存目录触发 `SIGKILL` 后重启，并移除 `r.ltkk.run` 的私网出站例外。相同 Tag、digest、原始 Manifest 字节和 Blob 仍命中，新的冷 Tag 因无法回源返回 `502`。SQLite 中保有原 Manifest 的 Blob 描述符；中断 staging 与无目录记录的 Blob 文件被清理，旧布局文件未触碰。第二个 Mirror 不能同时打开该目录。

缩小配额后，实测 Blob 按字节及条目上限分别淘汰，Manifest 固定记录不受影响；超出 Manifest 或 staging 配额返回 `507`。原已发布 Blob 被截断后返回 `500` 而不重新回源，另一个上游仓库不存在同一 digest 时仍返回 `404`。独立的压力场景也验证了全局/每上游的并发与暂存限制、活动读者不被回收、并发发布只保留同一份 Tag 绑定。

留存的 Mirror 已切换到新版持久缓存；本机 Docker Engine 通过 JWT/TLS 拉取 `registry.k8s.io/pause:3.10`，本机 Skopeo 完整拉取 `r.ltkk.run/library/alpine:latest` 并核对镜像层摘要。Zot、docker-auth 和旧版缓存目录均保留。

### 完整冷 Blob GET 提前出流

已授权且 Zot 真实缺失后，Mirror 按仓库、源和 digest 合并任务。单个后台生产者顺序读取上游、写一个暂存文件并增量计算 SHA-256；读取方通过各自的偏移读取已写入的内容，网络慢读和断连不控制生产者。暂存仍受原有的全局、每上游和单对象额度限制。

仅无 Range 或 HTTP 条件头、且总长可信的完整 GET 可提前出流。总长优先取已固定的 Manifest 描述符，并核对可用的上游 `Content-Length`；没有描述符时可用上游 `Content-Length`。长度未知或没有可提前发送的前缀时，先等待正式发布。提前出流带总 `Content-Length`，已发前缀未经整块验证；只有读到 HTTP 响应体结束、长度和 SHA-256 匹配且目录发布成功，才从正式缓存发送剩余字节。失败若发生在首字节之前，返回普通 Registry 错误；若已出流，则中止传输，不发送尾字节或追加 JSON。

冷 Range、条件请求只读正式发布的文件；热 GET 与 Blob HEAD 的分流不变。Nginx 入口应禁用 `/v2/` 的响应缓冲，或保留对 `X-Accel-Buffering: no` 的默认处理，避免缓存层或代理层吞掉提前出流的延迟收益。

**实测：** 用 1,073,754,169 字节的受控 Blob 验证客户端在上游未结束时已收到前缀；分别阻塞 EOF 和正式发布，最后一字节始终未发送。快慢读者和冷 Range 共用一次回源；所有客户端断开后，任务仍完成校验并发布。短读、超长、摘要错误和发布失败均中止已开始的 HTTP 响应，未留正式缓存，下一次请求可重试。未知总长等发布后才响应；冷、在途和已缓存三个状态的 Blob HEAD 均只得到 Zot 的结果。

保留的 JWT/TLS 环境已切到新版，仍使用同一个持久缓存目录。本机 Docker Engine 冷拉 `quay.io/libpod/alpine:latest`，本机 Skopeo 冷拉 `quay.io/libpod/busybox:latest` 并验证层摘要；Zot、docker-auth 和 Nginx 均保留。

### 上游 Range 续传

冷下载从完整顺序 GET 开始。若响应体中断、已暂存至少一字节但尚未到总长、总长可信、内容编码为 identity（或未声明），且响应有强 `ETag`，同一任务内可尝试一次即时续传。Mirror 对当前响应的最终资源 URL 发送 `Range: bytes=<已暂存字节数>-` 和 `If-Range: <原 ETag>`，不跟随新的重定向，也不把下游的 Range 或身份发给上游。

若任务最终因上游读取或续传失败而结束，合格的暂存前缀可留给同一仓库、上游和 digest 的下一次任务。新任务从规范上游 Blob URL 发起 Range 请求，可按正常上游策略重新获取重定向，不复用上一任务的签名 URL。仅同一强 `ETag`、覆盖完整剩余区间的 `206` 可拼接；若上游忽略 Range 返回 `200`，直接用完整响应重下；若 `206` 不匹配或返回 `416`，丢弃旧断点并重新发起完整 GET。完整长度、EOF 及 OCI SHA-256 校验通过后才发布，已出流客户端在发布前仍收不到最后一字节。多余响应字节、摘要不符或本地写入错误不会留下断点。

闲置断点按实际暂存字节占用全局和单上游预算，最多保留 128 个。预算不足或达到断点数量上限时优先淘汰闲置断点，不跨进程重启保留。普通下载仍不并行分片。

**实测：** 用真实 TLS 连接在写完前缀后主动断开，Mirror 从该字节偏移发送 `Range` / `If-Range`，保留原查询参数且未复制原请求的 Authorization 或 Cookie，续传后整块摘要一致。另用受控上游响应验证匹配 `206` 的尾字节在 EOF 和正式发布前扣留；`200`、错区间、弱或缺失验证器、重定向和实际体长错误均未发布，随后可重新从零下载。

新版留存入口通过本机 Docker Engine 拉取 `registry.k8s.io/pause:3.9`，以及本机 Skopeo 拉取 `docker.io/library/alpine:3.22` 并核对镜像层摘要。这两项是实际 Registry 的正常拉取回归，断线续传由上面的受控场景验收。

### 通用后端验收

使用 `-backend` 和独立空缓存实测 Distribution 2.8.3（Basic 和传统 Bearer）、Zot 2.1.23（Basic）及 Zot 2.1.15（传统 Bearer）。`/v2/` 与具体资源的 `401` 挑战保持原样，Bearer 资源挑战包含原仓库 scope；匿名、错误密码或错误仓库 scope 在预热后仍被拒绝。授权 Manifest GET/HEAD 可从后端类型化 `404` 回退，后端已有的同名 Tag 优先。Blob GET 回源后核对 SHA-256，Blob HEAD 冷、热仍返回后端 `404`。

Skopeo 在 Distribution Basic 入口直接拉取短名 `alpine:3.22` 并完成镜像复制；显式上游 `registry.k8s.io/pause:3.9` 的 GET/HEAD 也通过。新版另经 Zot 2.1.23 复测 RustFS：完整 Blob GET 的签名 `307 Location` 原样透传，可直接下载并校验；Range 仍由 Zot 返回 `206`。Zot 的 Bearer 测试覆盖 scope，不代表其 issuer 或 audience 校验通过。

### 发现与管理路由验收

Zot 2.1.23、Distribution 2.8.3 和 Distribution 3.1.2 各跑 31 组直连与经 Mirror 请求。HTTP 状态、响应体字节和所比较的 `Link`、`WWW-Authenticate`、`OCI-Filters-Applied`、CORS 等头一致。连接跟踪未发现非后端 IPv4/IPv6 拨号，四张缓存表保持为空；Zot 和 Distribution 2.8.3 随后的公网冷 Manifest 对照请求确实触发回源并写入缓存。

| 路由 | 实际后端行为（Mirror 透传） |
| --- | --- |
| `tags/list` | Zot 和 Distribution 3.1.2 按查询分页；2.8.3 在本次请求中返回两个 Tag。Mirror 对显式指定 Registry 的仓库仅在可信本地缺失时回源，不合并公网与本地标签；短名保持本地视图。 |
| `/v2/_catalog` | 三个后端均验证分页、末页和 Basic 鉴权挑战。 |
| `/v2/<name>/referrers/<digest>` | Zot 返回真实 OCI referrer，`artifactType` 精确筛选并保留 `OCI-Filters-Applied`。两版 stock Distribution 不提供该路由，原样返回 `404`；v3 的附件 Manifest 本身可写可读。 |
| `/v2/_zot/ext/mgmt` | Zot 的只读配置返回、错误凭据 `401`、查询和子路径行为均与直连一致；未将 Zot 允许匿名读取的配置误判为 Mirror 授权。Distribution 返回 `404`。 |

**Distribution 3.1.2 回退验收：** 该版本把缺失 Tag 和 Manifest digest 详情编码为字符串，例如 `unknown tag=3.22`、`unknown manifest name=alpine revision=sha256:…`；Mirror 与原始 Tag 或仓库及 digest 精确匹配。实测向独立空缓存分别发送 `alpine:3.22` 的 HEAD 和 GET，均获得相同的公网 Index；另用空缓存通过 Skopeo 完整复制 linux/amd64 镜像，核对子 Manifest、config、layer 的 SHA-256 和大小。匿名或错误 Basic 凭据仍收到后端 `401`，热 Blob HEAD 仍为 `404`，本地同名覆盖优先。实际 OCI Manifest 媒体类型协商失败的 `404` 原样透传，不触发回退。

### 历史认证、复用与 S3 验收

- **Basic：** 实际 Zot v2.1.15 使用两个 htpasswd 账号验证 `registry.k8s.io/pause:3.10`。有 `read` 权限的账号在空缓存和热缓存都得到 `200`，直接 Zot 返回 `404 NAME_UNKNOWN`；未登录和密码错误均为 `401`，有效账号没有仓库 `read` 权限时冷、热均为 `403`。Skopeo 复制了 linux/amd64 镜像，Manifest、config 和 layer 均核对摘要。Blob `GET` 成功，冷、热 Blob `HEAD` 仍与 Zot 一样返回 `404`。
- **出站复用：** 顺序 TLS 验收里，同一仓库两次 Manifest GET 和一次经 CDN 的 Blob GET 共用一次匿名令牌交换。另一个仓库和另一个 Registry 各自获取 token；同源资源 `401` 触发一次重新握手，响应挑战不能把别的仓库 scope 加进新令牌。耗尽一个 Registry 的突发额度不妨碍另一个 Registry 发请求。没有运行并发压测。
- **真实匿名 Bearer 上游：** 使用新版 Mirror 和空缓存，经 Basic 下游入口完整冷拉 Docker Hub `docker.io/library/alpine:3.22` 的 linux/amd64 镜像，核对 config 与 layer 的 SHA-256。

隔离环境使用 [RustFS](https://rustfs.com/) `1.0.0-beta.11` 和实际 S3 `storage.storageDriver`。Zot v2.1.15 与 v2.1.23 均完成镜像上传、拉取和 RustFS 对象核对。S3 Blob 重定向由 [Zot v2.1.18](https://github.com/project-zot/zot/releases/tag/v2.1.18) 引入，本轮在 v2.1.23 设置 `storage.redirectBlobURL: true`：

| 请求 | Zot v2.1.15 | Zot v2.1.23 经过启用 Basic 回退的 Mirror |
| --- | --- | --- |
| 已授权的完整 Blob GET | `200`，无 `Location` | `307`，`Location` 与直连 Zot 逐字一致 |
| 匿名 Blob GET | `401`，无 `Location` | `401`，无 `Location` |
| 已授权 Blob HEAD | `200` | `200` |
| 已授权 Blob Range | `206`，直接出流 | `206`，直接出流，范围与字节一致 |

签名 URL 不带 Registry `Authorization` 可直接从 RustFS 下载并通过 OCI 层摘要校验；移除签名查询参数则返回 `403`。Mirror 不跟随或改写 Zot 的 `Location`。部署时 S3 签名 URL 必须对客户端可达，且应使用受信任的 HTTPS；隔离 fixture 中的私网 HTTP 地址不适用于对外部署。

### 历史原生客户端 JWT/TLS 拉取

当时的 Mirror 使用独立空缓存，复用留存 Zot、签发端和私有 CA，不修改留存入口。三个客户端各自从空客户端存储起步，选中 `linux/amd64`，随后分别用原客户端存储和全新客户端存储再次拉取。Mirror 的发布日志确认各 Tag 的 Index、所选子 Manifest 和 Zot 缺失的 Blob 已冷回源；`pause:3.10` 的 config Blob 已在 Zot，直接由 Zot 提供。

| 客户端 | `registry.k8s.io/pause` Tag | 所选 Manifest SHA-256 |
| --- | --- | --- |
| ctr + 独立 containerd 2.1.9 | `3.9` | `8d4106c88ec0bd28001e34c975d65175d994072d65341f62a8ab0754b0fafe10` |
| nerdctl 2.3.4 + 独立 containerd 2.1.9 | `3.10`，另测直接拉取子 digest | `7c38f24774e3cbd906d2d33c38354ccf787635581c122965132c9bd309754d4a` |
| Podman 5.8.10 | `3.10.1` | `e5b941ef8f71de54dc3a13398226c269ba217d06650a21bd3afcf9d890cf1f41` |

三者均无 Blob HEAD，Blob HEAD 只查 Zot 没有阻断本轮冷拉。ctr 用 `--local --platform linux/amd64 --skip-metadata`；不跳过非目标平台元数据时，原配额下出现 `503`。nerdctl 用 `--platform linux/amd64 --unpack=false` 且核对了本地 content store 中 config 与层的摘要；隔离 daemon 上的 snapshot 解包遇到 `no unpack platforms defined`，未宣称解包或运行容器通过。没有为每种客户端重跑 Push/同名覆盖矩阵。

### Linux 平台与同名覆盖验收

使用 `d48df0e333` 构建的 Mirror 和公网 `registry.k8s.io/pause:3.10.1`。该 Index 的 Linux 子项为 `amd64`、`arm/v7`、`arm64`、`ppc64le` 和 `s390x`。按平台拉取并核对 OCI 子 Manifest 和 config，不执行异架构二进制；该 Index 的两个 Windows 子项不在本次 Linux 验收范围。

| 客户端 | 公网拉取 | 同名覆盖 |
| --- | --- | --- |
| Docker Engine 28.5.2 | 独立 vfs 存储，`pull --platform` 拉取并解包全部五个 Linux 子项 | Docker 自己 Push `linux/amd64`；下一次 Pull 获得覆盖版。覆盖期间可拉旧 amd64/arm64 digest；经 Mirror 删除覆盖后，Tag 恢复公网版本。 |
| Podman 5.8.10 | 独立 vfs 存储，`pull --policy always --platform` 拉取并解包全部五个 Linux 子项 | Podman 自己 Push `linux/amd64`，验证同样的覆盖、旧 digest 和删除恢复闭环。 |
| ctr / containerd 2.1.9 | 独立 daemon，`--local --snapshotter native --skip-metadata`，核对全部五个 Linux 子项及 committed snapshot | ctr 自己以 `pause:3.9` 的对应平台版本覆盖 `3.10.1`；五个平台逐一验收即时覆盖、旧 digest 和删除恢复。 |
| nerdctl 2.3.4 / containerd 2.1.9 | `--snapshotter native --unpack=true --platform`，核对全部五个 Linux 子项及 committed snapshot | nerdctl 自己 Push，五个平台逐一验收同样的闭环。 |

Docker 和 Podman 各自使用独立 Distribution 2.8.3、空 Mirror 缓存和受信任的临时 TLS CA；读写客户端存储分离，确保覆盖后的第一次 Pull 真实下载新层。

ctr 和 nerdctl 各自使用独立 containerd、Distribution 2.8.3、私有回环 HTTP 和空 Mirror 缓存；每个阶段换 containerd namespace。将下列条目配置到 nerdctl 使用的 daemon，解决了此前隔离环境的 `no unpack platforms defined`；验收检查的是实际 committed snapshot，不是仅下载内容。

```toml
[[plugins.'io.containerd.transfer.v1.local'.unpack_config]]
  platform = "linux/amd64"
  snapshotter = "native"
```

nerdctl 选择非本机平台时，镜像大小报告可能提示本机 amd64 子项未下载；该提示未影响 Pull 退出状态、所选平台的完整摘要或 snapshot 验证。

## Smoke：按阶段执行

先完成 [README 的本机启动](../README.md#本机启动)，在同一个 Bash 子 shell 中依次运行下列命令。每次从空 Zot 和空 Mirror 缓存开始。下述状态码、digest 和日志是**验收预期**，不是运行记录。只从上游读，唯一的 Push 和 Delete 目标是本次启动的本地 Mirror。

```bash
edge_curl() { curl --cacert "$scratch/trust/ca.crt" "$@"; }
issue_token() {
  local account=$1 scope=$2
  edge_curl -fsS --netrc-file "$scratch/$account.netrc" --get \
    --data-urlencode "service=$authority" --data-urlencode "scope=$scope" "$mirror/auth" |
    jq -er '(.token // .access_token) | select(type == "string" and length > 0)'
}
issue_headers() {
  local token
  token=$(issue_token reader "repository:$repo:pull")
  printf 'Authorization: Bearer %s\n' "$token" >"$scratch/reader.headers"
  token=$(issue_token writer "repository:$repo:pull,push")
  printf 'Authorization: Bearer %s\n' "$token" >"$scratch/writer.headers"
}
mirror_curl() { edge_curl -H "@$scratch/reader.headers" "$@"; }
for account in reader writer; do
  skopeo login --authfile "$scratch/$account.auth.json" --cert-dir "$scratch/trust" \
    --username "$account" --password-stdin "$authority" <"$scratch/$account.password"
done
printf '{"auths":{"%s":{}}}\n' "$authority" >"$scratch/docker/config.json"
docker --config "$scratch/docker" login --username reader --password-stdin \
  "$authority" <"$scratch/reader.password"
issue_headers

# 不带身份、或身份有效但没有原始仓库的 pull scope，都不是可回退的缺失。
check_auth_denial() {
  local status
  status=$(edge_curl -sS -D "$scratch/denial.headers" -o /dev/null \
    -w '%{http_code}' "$@" "$mirror/v2/$repo/manifests/$tag")
  case "$status" in
    401) grep -qi '^WWW-Authenticate:' "$scratch/denial.headers" ;;
    403) : ;;
    *) printf '预期后端拒绝，实际 HTTP %s\n' "$status" >&2; return 1 ;;
  esac
}
check_auth_denial
wrong=$(issue_token reader 'repository:docker.io/library/busybox:pull')
printf 'Authorization: Bearer %s\n' "$wrong" >"$scratch/wrong.headers"
unset wrong
check_auth_denial -H "@$scratch/wrong.headers"
```

认证失败的状态和挑战由后端决定：挑战通常是带 `WWW-Authenticate` 的 `401`，也可能直接拒绝为 `403`。手工分阶段操作超过 token 的 `900` 秒有效期时，重新运行 `issue_headers`。

### 1. 固定公网 Manifest，验证冷 Blob HEAD

用 Skopeo 匿名直读上游的 Docker Manifest List，然后通过 Mirror 分别读取根清单与 Linux/amd64 子清单。验证根清单原始字节和子清单 digest，再从子清单取 config 和首个层的描述符。

```bash
ref="docker://$authority/$repo"
api="/v2/$repo"
oci_manifest=application/vnd.oci.image.manifest.v1+json
docker_list=application/vnd.docker.distribution.manifest.list.v2+json
docker_manifest=application/vnd.docker.distribution.manifest.v2+json
sha256_file() {
  local hash
  hash=$(sha256sum "$1")
  printf 'sha256:%s\n' "${hash%% *}"
}
http_head_code() { mirror_curl -sSI -o /dev/null -w '%{http_code}' "$1"; }
zot_http() {
  docker logs "$zot_id" 2>&1 |
    jq -c 'select(.module == "http" and .message == "HTTP API") | {method, path, statusCode}'
}

skopeo inspect --raw --no-creds --tls-verify=true "docker://$repo:$tag" >"$scratch/public-root.json"
jq -e --arg mt "$docker_list" '.mediaType == $mt' "$scratch/public-root.json"
public_digest=$(sha256_file "$scratch/public-root.json")
child_digest=$(jq -er '
  [.manifests[] | select(.platform.os == "linux" and .platform.architecture == "amd64")] |
  select(length == 1) | .[0].digest
' "$scratch/public-root.json")

blob_dir="$scratch/cache/mirror-v1/blobs"

mirror_curl -fsSI -H "Accept: $docker_list" "$mirror$api/manifests/$tag" |
  tr -d '\r' | grep -Fxi "Docker-Content-Digest: $public_digest"
test -z "$(find "$blob_dir" -type f -print -quit)"

skopeo inspect --raw --authfile "$scratch/reader.auth.json" --cert-dir "$scratch/trust" \
  "$ref:$tag" >"$scratch/mirror-root.json"
cmp "$scratch/public-root.json" "$scratch/mirror-root.json"
test "$(grep -Fc 'mirror manifest published digest=' "$scratch/mirror.log")" -eq 1
test "$(mirror_curl -sS -o /dev/null -w '%{http_code}' -H "Accept: $oci_manifest" \
  "$mirror$api/manifests/$tag")" = 406
test -z "$(find "$blob_dir" -type f -print -quit)"

skopeo inspect --raw --authfile "$scratch/reader.auth.json" --cert-dir "$scratch/trust" \
  "$ref@$child_digest" >"$scratch/public-child.json"
test "$(sha256_file "$scratch/public-child.json")" = "$child_digest"
test "$(grep -Fc 'mirror manifest published digest=' "$scratch/mirror.log")" -eq 2
jq -e --arg mt "$docker_manifest" '.mediaType == $mt and (.layers | length > 0)' \
  "$scratch/public-child.json"
layer=$(jq -er '.layers[0].digest' "$scratch/public-child.json")
layer_size=$(jq -er '.layers[0].size | select(. >= 16)' "$scratch/public-child.json")
old_config=$(jq -er '.config.digest' "$scratch/public-child.json")
old_config_size=$(jq -er '.config.size | select(. >= 16)' "$scratch/public-child.json")
test -z "$(find "$blob_dir" -type f -print -quit)"
test "$(http_head_code "$mirror$api/blobs/$layer")" = 404
test -z "$(find "$blob_dir" -type f -print -quit)"
zot_http | jq -ce --arg path "$api/blobs/$layer" \
  'select(.method == "HEAD" and .path == $path and .statusCode == 404)'
```

预期：Manifest 内容逐字节相同，冷 HEAD 返回 Zot 的 `404`，Zot 日志记录该 HEAD，磁盘没有 Blob。缓存和 Zot 日志不是完整的上游网络记录；它们不能单独排除一个不写缓存的上游请求。

### 2. 按需缓存层，确认热 Blob HEAD 仍只看 Zot

先用冷 Range 拉首个层的 16 字节，再读取完整 Blob 做 SHA-256 和内容核对；接着用 Skopeo 拉完整镜像到本地目录，作为 Push 源。完成后同一层的前端 HEAD 仍须返回 `404`。

```bash
check_range() {
  local url=$1 size=$2 expected=$3
  test "$(mirror_curl -fsS --range 0-15 -D "$scratch/range.headers" \
    -o "$scratch/range.body" -w '%{http_code}' "$url")" = 206
  tr -d '\r' <"$scratch/range.headers" | grep -Fxi "Content-Range: bytes 0-15/$size"
  head -c 16 "$expected" | cmp - "$scratch/range.body"
}

# 先发 Range；等它完成后，才发完整 GET。
test "$(mirror_curl -fsS --range 0-15 -o "$scratch/cold.range" \
  -w '%{http_code}' "$mirror$api/blobs/$layer")" = 206
mirror_curl -fsS "$mirror$api/blobs/$layer" -o "$scratch/layer.blob"
test "$(sha256_file "$scratch/layer.blob")" = "$layer"
head -c 16 "$scratch/layer.blob" | cmp - "$scratch/cold.range"
test "$(find "$blob_dir" -type f | wc -l)" -eq 1
test "$(grep -Fc "mirror blob published digest=$layer " "$scratch/mirror.log")" -eq 1
check_range "$mirror$api/blobs/$layer" "$layer_size" "$scratch/layer.blob"
test "$(mirror_curl -sS --range "$layer_size-" -o /dev/null -w '%{http_code}' \
  "$mirror$api/blobs/$layer")" = 416

skopeo --override-os linux --override-arch amd64 copy --preserve-digests \
  --src-authfile "$scratch/reader.auth.json" --src-cert-dir "$scratch/trust" \
  "$ref:$tag" "dir:$scratch/public-image"
cmp "$scratch/public-child.json" "$scratch/public-image/manifest.json"
test "$(http_head_code "$mirror$api/blobs/$layer")" = 404
zot_http | jq -ce --arg path "$api/blobs/$layer" \
  'select(.method == "HEAD" and .path == $path and .statusCode == 404)'
```

预期：第一条冷 Range 只导致一个 Blob 发布，Range 和完整 GET 内容一致；即使完整镜像已从 Mirror 拉过，Zot 仍缺该层，故热 HEAD 仍是 `404`，不会让接下来的 Push 跳过上传。

### 3. 复用层，从本地目录 Push 同名覆盖

给镜像 config 加一个 label，并用新 config 的 SHA-256 和大小更新子清单。这样公网的旧 config 仍只在 Mirror，可用于下一阶段的 Range 验收。`dir:` 目录用不含 `sha256:` 前缀的 digest 作 Blob 文件名。Push 时用 `--format oci` 写入同名 Tag，保留原层。

```bash
cp -a "$scratch/public-image" "$scratch/overlay"
jq '.config.Labels["org.example.oci-mirror.poc"] = "zot-overlay"' \
  "$scratch/public-image/${old_config#sha256:}" >"$scratch/overlay-config.json"
new_config=$(sha256_file "$scratch/overlay-config.json")
test "$new_config" != "$old_config"
config_size=$(wc -c <"$scratch/overlay-config.json")
mv "$scratch/overlay-config.json" "$scratch/overlay/${new_config#sha256:}"
jq --arg digest "$new_config" --argjson size "$config_size" \
  '.config.digest = $digest | .config.size = $size' \
  "$scratch/public-child.json" >"$scratch/overlay/manifest.json"

skopeo copy --format oci --digestfile "$scratch/pushed.digest" \
  --dest-authfile "$scratch/writer.auth.json" --dest-cert-dir "$scratch/trust" \
  "dir:$scratch/overlay" "$ref:$tag"
overlay_digest=$(cat "$scratch/pushed.digest")
test "$overlay_digest" != "$public_digest"
test "$overlay_digest" != "$child_digest"
# Push 完成后，第一次从 Tag Pull 就必须得到 Zot 覆盖版。
skopeo copy --preserve-digests \
  --src-authfile "$scratch/reader.auth.json" --src-cert-dir "$scratch/trust" \
  "$ref:$tag" "dir:$scratch/zot-image"
test "$(sha256_file "$scratch/zot-image/manifest.json")" = "$overlay_digest"
jq -e --arg mt "$oci_manifest" --arg layer "$layer" --arg config "$old_config" \
  '.mediaType == $mt and .layers[0].digest == $layer and .config.digest != $config' \
  "$scratch/zot-image/manifest.json"
test "$(http_head_code "$mirror$api/blobs/$layer")" = 200
image="$authority/$repo:$tag"
docker --config "$scratch/docker" pull --platform linux/amd64 "$image"
docker --config "$scratch/docker" image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' \
  "$image" | grep -Fx "$authority/$repo@$overlay_digest"

zot_http | jq -c --arg prefix "$api/" 'select(.path | startswith($prefix))'
```

对照 Zot 日志：该层的 HEAD 从 `404` 变为 `200`，其间有 Blob 上传会话完成（上传 `PUT` 的查询中可找到该层 digest）以及同名 Tag 的 Manifest `PUT` 返回 `201`。镜像已缓存但仍成功上传共享层，才满足 [0002 §6 第 2 项](../.omp/specs/0002-mirror-zot-overlay.md#6-验收) 的覆盖场景。

### 4. 按旧 digest Pull，删除覆盖后再 Pull Tag

覆盖存在时，按原根 digest 读取公网列表，再按原子清单 digest 拉完整旧镜像。Range 使用旧 config（不是已上传到 Zot 的共享层），确保此时确实读取 Mirror 的数据。最后删除本次测试写入的本地 Tag，检查 Zot 已缺失、但前端仍能拉取原公网列表与镜像。

```bash
skopeo inspect --raw --authfile "$scratch/reader.auth.json" --cert-dir "$scratch/trust" \
  "$ref@$public_digest" >"$scratch/old-root.json"
cmp "$scratch/public-root.json" "$scratch/old-root.json"
skopeo copy --preserve-digests \
  --src-authfile "$scratch/reader.auth.json" --src-cert-dir "$scratch/trust" \
  "$ref@$child_digest" "dir:$scratch/old-image"
cmp "$scratch/public-child.json" "$scratch/old-image/manifest.json"
test "$(http_head_code "$mirror$api/blobs/$old_config")" = 404
check_range "$mirror$api/blobs/$old_config" "$old_config_size" \
  "$scratch/public-image/${old_config#sha256:}"

test "$(edge_curl -fsS -H "@$scratch/writer.headers" -X DELETE -o /dev/null \
  -w '%{http_code}' "$mirror$api/manifests/$tag")" = 202
test "$(curl -sSI -H "@$scratch/reader.headers" -o /dev/null -w '%{http_code}' \
  "$zot$api/manifests/$tag")" = 404
skopeo inspect --raw --authfile "$scratch/reader.auth.json" --cert-dir "$scratch/trust" \
  "$ref:$tag" >"$scratch/fallback-root.json"
cmp "$scratch/public-root.json" "$scratch/fallback-root.json"
skopeo --override-os linux --override-arch amd64 copy --preserve-digests \
  --src-authfile "$scratch/reader.auth.json" --src-cert-dir "$scratch/trust" \
  "$ref:$tag" "dir:$scratch/fallback-image"
cmp "$scratch/public-child.json" "$scratch/fallback-image/manifest.json"
docker --config "$scratch/docker" pull --platform linux/amd64 "$image"
docker --config "$scratch/docker" image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' \
  "$image" | grep -Fx "$authority/$repo@$public_digest"
printf '公网/回退根 digest: %s\n旧子清单 digest: %s\nZot 覆盖 digest: %s\n' \
  "$public_digest" "$child_digest" "$overlay_digest"
```

后端不可达不是可信缺失；即使缓存中有固定 Tag，也不得跳过后端。当前 smoke 流程不以停掉后端来注入故障。

不要在 Push 之后用共享层的 Range 探测 Mirror 的 `416`：Zot 已有这个层，响应由 Zot 决定。Zot v2.1.15 实测对该层的越界 Range 返回 `500`，Mirror 按规格透传，不回退。

检查所需日志后在子 shell 执行 `exit`，由 [README 的清理流程](../README.md#验收与清理) 停止服务并移除临时文件。要重跑，请重新创建空环境。

## 历史 P0 实测（旧版 Mirror）

- 本机 Skopeo 1.22.0 一次登录完成 `r.ltkk.run/library/alpine:latest` 的冷拉、同名 OCI 覆盖、覆盖版回读、旧 digest 读取和删除后回退。当时错误 `aud` 的读写、错误 `iss`、过期、缺 `exp`、未来 `nbf`、错误签名、错误仓库 scope 和匿名热读均返回 `401`。这些结果包含旧版 Mirror 独立验证 JWT 的行为，不是当前版本的认证保证；当前结果取决于后端。
- 本机 Docker Engine 28.5.2 完成 `registry.k8s.io/pause:3.10` 的登录和 `linux/amd64` 冷拉。Zot 初次因未启用 Docker schema 2 兼容项返回 `415`；设置 `http.compat: ["docker2s2"]` 后，已验证 `p0-docker-smoke` 标签 Push 成功。宿主机的 hosts、证书和默认 Docker daemon 配置均未改动，测试使用了隔离挂载和临时 Docker daemon。
- 留存的 Zot 通过入口处理分块上传，`POST` / `PATCH` 返回 `202`；查询会话返回 `204` 和正确的 Range，Location 保持相对路径。带源和目标仓库 scope 的跨仓库 mount 由 Zot 返回 `201`。
- 默认签发 ACL 与默认 Registry allow 实测拉取未单列的 `quay.io/libpod/alpine:latest`；没有额外授权的本地短名仍返回 `401`。
- 受控上游日志显示：裸 `404`、`DENIED`、错误 detail、后端 HEAD/GET 不一致和 `429` 都未产生回源；有效缺失才回源。匿名 token realm 无入站凭据，Registry 只收到自己的上游 Bearer token，跨域 CDN 无 Authorization 或 Cookie。私网 Registry 和重定向 CDN 均须各自显式允许，deny 优先于 allow。

## 更早的匿名 PoC 与动态回源历史记录

旧版匿名 PoC 曾在 Zot v2.1.15、Skopeo v1.22.0 上通过当时的五阶段流程。公网根清单为 `sha256:ee6521f290b2168b6e0935a181d4cff9be1ac3f505666ef0e3c98fae8199917a`，同名 Zot 覆盖为 `sha256:63881a70fa9f26ae2feb4987058dd5a0b1fb93f823b5d3d1e96a4103724aadec`；删除后字节级恢复公网根清单。

私网 DNS 例外单独验收：未配置 allowlist 或只列 `ltkk.run` 时 `r.ltkk.run` 的冷读返回 `502`；列精确主机 `r.ltkk.run` 后通过 Skopeo 完整匿名拉取 `library/alpine:latest`，Manifest 原始字节和层 SHA-256 均与上游一致。直接配置 `172.16.56.2` 为仓库主机或 allowlist 项都被拒绝。

动态回源在隔离 JWT fixture 下实测完整拉取 `registry.k8s.io/pause:3.10`、`r.ltkk.run/library/alpine:latest` 和省略 Tag 的 `docker.io/library/alpine`，并校验落盘层摘要。当时两个短名默认不回退，逐个批准后可拉取；三个 Docker Hub 拼写和 `r.ltkk.run` 上碰巧相同的 Blob 分别保存在四个独立缓存作用域。显式名的 JWT 不能授权短名（`401`）；Registry 同时在 allowlist 和 denylist 时不回源（`404`）。当前版本不再要求逐个批准短名，但仍由后端按原仓库名决定授权。

### 复用留存的 JWT fixture

**不要在现有 Docker daemon 的网络命名空间内启动第二个 rootful `dockerd`。** `--bridge none` 启动时会删除同一网络命名空间里已有的 `docker0`；只用 `unshare --mount`，或分开 socket、data-root、exec-root 并禁用 iptables，都不能保护现有网桥。

验收优先复用现有 daemon。必须启动独立 daemon 时，使用一次性 VM，或在 `unshare --mount --net --propagation private` 启动的独立网络命名空间中运行：先确认 `/proc/self/ns/net` 的标识不同于外层，再启动 daemon，并在同一隔离环境部署测试 fixture。独立网络命名空间不能直接复用下文留存 fixture 的私有 Docker 网络；不要为了连通性去掉 `--net`。

若本机已建好留存 fixture，连接配置在 `.git/oci-mirror-jwt-fixture/env`，与 README 的临时环境无关。不要停止 Zot、删除覆盖或运行临时环境的清理步骤；仅使用读取命令。宿主机和 Docker daemon 已能解析该域名并信任 fixture CA 时，直接使用宿主机上的 Skopeo 和 Docker：

```bash
source .git/oci-mirror-jwt-fixture/env
skopeo inspect --raw --authfile "$JWT_READER_AUTHFILE" --cert-dir "$JWT_CA_DIR" \
  "docker://$JWT_AUTHORITY/registry.k8s.io/pause:3.10"
(
  docker_config=$(mktemp -d)
  trap 'rm -rf -- "$docker_config"' EXIT
  printf '{"auths":{"%s":{}}}\n' "$JWT_AUTHORITY" >"$docker_config/config.json"
  docker --config "$docker_config" login --username "$(awk '$3 == "login" {print $4; exit}' "$JWT_READER_NETRC")" \
    --password-stdin "$JWT_AUTHORITY" <"$JWT_READER_PASSWORD_FILE"
  docker --config "$docker_config" pull --platform linux/amd64 "$JWT_AUTHORITY/registry.k8s.io/pause:3.10"
)
```

留存 fixture 没有发布宿主机端口。若宿主机未配置解析和信任，可用隔离 Docker 网络、容器内 hosts 和独立 CA 进行 Skopeo 读取；这不是宿主机 Docker 拉取的替代验收：

```bash
source .git/oci-mirror-jwt-fixture/env
docker run --rm --network "$JWT_NETWORK" --add-host "$JWT_HOST:$JWT_IP" \
  --user "$(id -u):$(id -g)" \
  -v "$JWT_CA_DIR:/trust:ro,z" -v "$JWT_READER_AUTHFILE:/auth.json:ro,z" \
  skopeo:latest inspect --raw --authfile /auth.json --cert-dir /trust \
  "docker://$JWT_AUTHORITY/registry.k8s.io/pause:3.10"
```

## 延后项与下一阶段顺序

1. **部署验证。** 上线前用选定的后端版本和认证配置核对具体资源的鉴权、可信缺失及 `Location` 可达性。若后端用类型化缺失隐藏拒绝、或启用其自身的回源代理，则不满足本地优先契约。
2. **续传兼容性。** 每次 Range 请求都必须覆盖剩余完整区间；上游不支持该区间或验证器已变更时，跨任务重试可能回退到完整下载。
3. **客户端边界。** 只声明实测的版本、拉取方式和平台。若某客户端依赖 Blob HEAD `200` 才能 Pull，不能靠伪造成功响应通过验收。本轮不追加 Zot 故障注入和后端超时验收。
