跨网段部署、Gateway 与 IAM 改造调研

调研日期：2026-10-20。范围：当前工作区中的 Go 平台代码、Compose 配置及官方技术资料。本文为设计建议，未启动分网段环境、注入故障或完成跨机实测。

2026-10-30 补充了文末的 Kubernetes 调度与管理方案。前文“当前实现”描述保留为 10 月 20 日的调研快照；最新 Compose 已增加多副本、固定 IAM 签名密钥挂载、独立迁移进程和退出预算，不能继续把这些视为尚未完成的工作。

这里把“跨端”理解为跨主机、跨网段或跨园区部署。如果只是浏览器、桌面端、移动端接入同一后端，主要变化是客户端登录流程与令牌存储，不必因此拆分后端网段。

结论：可以用 Docker Compose 的多个 bridge 网络与不同 subnet 做第一阶段验证。网络可达性、应用路由和身份权限必须分别设计；修改 Gateway 的 upstream 地址，不能自动提供跨网段路由、数据隔离或权限隔离。

结合项目规模，建议先完成单 Gateway 的分网段部署和服务身份改造；确实存在多个独立园区、安全域或故障域后，再引入各域 Gateway。IAM 先保持实时授权语义，测出跨网段延迟与可用性影响，再决定哪些操作允许本地授权。

以下关于架构、缓存时间和故障处理的具体选择是本项目建议，并非 Docker 或 OAuth 标准强制要求。

当前实现中与本次部署直接相关的事实如下。

| 位置 | 当前行为 | 跨网段部署的影响 |
| --- | --- | --- |
| `platform/cmd/gateway/main.go` | 按 `/api/v1/...` 前缀转发到四个固定配置的 upstream；没有用户认证中间件 | 支持修改 URL，但尚无按站点选择路由、站点权限校验或域间服务身份 |
| `platform/internal/asset/auth.go` | 每次授权请求远程调用 IAM 的 `/api/v1/auth/authorize`，客户端总超时为 5 秒 | IAM 链路进入业务请求的同步关键路径 |
| `platform/cmd/task-report-service/main.go` | 复用资产模块的 IAMAuthorizer | 任务 API 同样依赖 IAM 连通性 |
| `platform/internal/iam/service.go` | 验签后查询用户当前状态及 `permissions_version` | 能在后续授权时发现禁用和权限版本变更，但需要 IAM 及数据库可用 |
| `platform/internal/iam/token.go` | RS256；校验 issuer、audience、到期时间；当前签名头没有 `kid`，验签对象和签名私钥绑定 | 本地公钥验签与密钥轮换需要拆出独立能力 |
| `platform/cmd/iam-service/main.go` | 未配置私钥时生成临时 RSA 密钥 | 当前 Compose 没有挂载固定签名密钥；重启会改变密钥，简单扩成多副本会产生相互不认令牌的问题 |
| `platform/internal/asset/internal_http.go` | 内部接口只校验共享 `X-Internal-Token`，接受调用者给出的 `global`、部门范围和敏感字段开关 | 共享密钥持有者可以提出很宽的数据范围，缺少逐调用者、逐操作的权限限制 |
| `platform/internal/taskcenter/service.go`、`worker.go` | 创建任务时保存授权范围；执行导出时从任务输入恢复范围 | 需定义任务排队期间撤权后，是否仍允许执行；当前执行路径未重新查询 IAM |
| `compose.yaml` | 未显式配置 networks，服务使用默认网络；多服务共用数据库凭据，部分服务继承 bootstrap 密码、MinIO root 凭据和内部令牌 | 单纯增加 subnet 仍不能解决共享凭据和数据库权限边界问题 |

`governance-service` 当前是工程基线占位进程，不能把它视为已经具有与资产服务相同的权限实现。

网络设计应先确定谁需要访问谁。

同一受控内网的多个子网，可以采用一个具备高可用能力的入口 Gateway。操作系统路由、VPN、云网络互联及防火墙保证它能访问各域入口；Gateway 按固定配置做 HTTP 转发。容器名在 Compose 网络中有效，跨主机后需要改为实际可解析的服务域名或负载均衡地址。

如果有多个独立园区或云与本地机房，适合采用下面的逻辑拓扑。每个 Gateway 框代表可部署多个实例的逻辑组件。

```mermaid
flowchart LR
    U[客户端] -->|HTTPS| E[统一入口 Gateway]
    E -->|受控链路及 mTLS| A[区域 A Gateway]
    E -->|受控链路及 mTLS| B[区域 B Gateway]
    A --> S1[A 域业务服务]
    B --> S2[B 域业务服务]
    E -->|登录及刷新| I[IAM]
    S1 -.->|实时授权或策略同步| I
    S2 -.->|实时授权或策略同步| I
    S1 --> D1[A 域数据设施]
    S2 --> D2[B 域数据设施]
```

各域网关只开放本域允许的 API；数据库、消息队列和管理接口保留在对应数据域。域内服务调用可直接使用受保护的内部入口，不要求所有请求绕回外部 Gateway。如果中央入口中断后园区仍需独立使用，还必须提供本地客户端入口、DNS、必要的本地数据及明确的离线授权方案；增加区域 Gateway 本身不等于离线可用。

如果边缘网络只允许向外建立连接，需要由边缘主动建立受认证的隧道或采用消息任务方式。中央 Gateway 不能凭配置直接访问 NAT 后未开放的服务。

建议的访问矩阵如下；这是逻辑允许方向，需要防火墙、代理策略或其他网络策略落实。Compose 共同网络成员之间的连通性本身没有这种单向含义。

| 发起方 | 目标 | 允许内容 |
| --- | --- | --- |
| 浏览器/客户端 | Web 或入口 Gateway | HTTPS；统一域名下提供前端与 API |
| 入口 Gateway | IAM 对外入口、各域 API 入口 | 固定路由和指定端口 |
| 资产服务、任务 API | IAM 内部授权入口 | 经过服务身份认证的授权请求 |
| 任务 API | 资产内部入口 | 统计等实际需要的操作，按调用者收窄 |
| Worker | 资产内部入口 | 有效任务委托范围内的导入、导出 |
| 各业务服务 | 所属数据库 | 独立数据库账号和相应 schema 权限 |
| Publisher、Worker | RabbitMQ | 独立账号、vhost/队列权限；生产使用加密连接 |
| 任务 API、Worker | 对象存储 | 独立凭据及桶/对象前缀权限 |
| 运维入口 | 管理接口、诊断接口 | 独立访问路径，不通过公共业务路由 |

子网之间配置默认拒绝，只开放矩阵中的目标、端口和方向。避免不重叠地址规划被遗漏，也要检查企业 VPN、宿主机、云 VPC 与容器 CIDR 的冲突。若最终使用 Kubernetes，NetworkPolicy 需要支持它的网络插件才能生效，不能只创建策略对象便认定隔离完成。[Kubernetes 官方说明](https://kubernetes.io/docs/concepts/services-networking/network-policies/)

Gateway 需要改进的主要是路由边界和故障边界。

- 从“每个服务一个 URL”逐步演进为受控路由表，例如“站点 + API 前缀 → 区域入口”。只由运维配置维护目标白名单，不能把客户端传入的任意 URL 当 upstream。
- 如果站点对应权限边界，先校验用户可访问的站点，再选择路由；区域服务还应独立校验所属站点。不能只凭 `X-Site-ID` 或来源 IP 授权。
- 对外 HTTPS；域间及敏感服务调用采用 mTLS，验证证书链、服务名称与调用者身份。当前 `servicekit.Run` 使用普通 HTTP，可通过应用 TLS 配置或受控代理逐步实现。
- 在可信入口清理外部注入的身份头和内部令牌头；`Forwarded`、`X-Forwarded-*` 只信任确定的代理链。当前代码清理 `Origin` 是 CORS 行为，不构成身份边界。
- 为连接、TLS 握手、等待响应头及整体请求分别设定预算；与服务端当前 30 秒读写超时协调。普通 API 与大文件传输采用不同预算。
- 按区域限制并发、连接池和失败重试，避免区域 A 超时占满全局资源。读请求可按策略重试；写请求必须有幂等保障才能自动重试。
- 保留 request ID，增加区域、调用服务、授权耗时、超时和拒绝原因的可观测性。鉴权依赖故障与凭据错误应区分为可用性错误和 401/403。
- 公共路由只开放必要 API，内部授权及 `/internal` 接口采用独立入口或显式路由限制。现有 `/api/v1/auth` 前缀会覆盖 `/authorize`；收拢它之前需核对客户端依赖。

IAM 应区分用户身份、服务身份和具体资源权限。

Gateway 适合做身份初筛、路由访问检查和限流；业务服务负责操作权限、部门/所有者范围、敏感字段和对象归属检查。网关通过检查后，业务服务仍应验签或验证具有明确受众的可信签名上下文。不要把客户端可伪造的明文身份头当作权限依据。

项目已有部门和所有者范围，应继续由业务查询落实。只有不同站点确实代表资源或租户边界时，才增加 `site_id`、`tenant_id` 及相应授权关系，并让查询、按 ID 读取、统计、导入导出、任务与对象存储访问一致遵守该边界。网络地址不应成为租户身份。

关于远程 IAM 与本地验签，可以分阶段选择：

| 方案 | 优点 | 成本及语义 |
| --- | --- | --- |
| 保持每次远程授权 | 保留当前实时用户状态和权限版本检查，改动较小 | 请求依赖 IAM 链路；优先解决链路、超时和高可用 |
| 本地验签，授权仍远程查询 | 可以提前拒绝无效令牌，为后续优化做准备 | 合法请求仍需要跨网段访问 IAM，不应宣称已经消除延迟 |
| 本地验签与本地策略/授权缓存 | 减少同步跨域调用，部分请求可在限定条件下继续服务 | 引入撤权传播延迟、缓存过期及分区期间的一致性问题 |

本地验签需要独立的公钥 verifier、可信 issuer 配置、JWKS 分发与缓存、`kid` 密钥选择和轮换机制。校验允许的算法、签名、issuer、audience、有效时间与令牌用途。公钥可以分发，签名私钥保留在受控签发端；不要为了让服务验签而把 IAM 私钥复制给业务服务。未知 `kid` 可触发受限刷新，仍无法匹配则拒绝；不能根据不可信令牌里的 URL 任意下载公钥。[JWT 安全实践](https://www.rfc-editor.org/rfc/rfc8725.html)、[JWK 标准](https://www.rfc-editor.org/rfc/rfc7517.html)

**本地 JWT 验签成功，只能证明令牌满足所检查的签名和声明条件，不能证明用户此刻没有被禁用。**

当前实时 `permissions_version` 检查不能仅靠 JWT 中同名字段替代，必须有可信的当前版本来源。建议保留高敏感操作的在线检查；低风险读取如允许缓存，可先以几十秒的可配置新鲜度窗口作为测试参数，再用业务要求确定最终值。缓存键至少区分令牌/会话、操作、资源域和策略版本，不能只按用户 ID 缓存“允许”。

缓存不能超过令牌有效期；部门树、角色策略、站点授权变化同样需要使相关缓存失效。采用事件通知时，还要有版本校验、定期对账和漏事件恢复。副本读取也需明确复制延迟对撤权生效时间的影响。OAuth 的 introspection 标准明确指出，缓存会在性能和信息实时性之间引入取舍；本项目当前 `/authorize` 是自定义协议，并非已经实现了该标准接口。[RFC 7662](https://www.rfc-editor.org/rfc/rfc7662.html)

网络分区时无法同时保证“中心刚撤权就立刻生效”和“所有离线请求持续可用”。建议默认规则是：必须实时确认权限的操作，在 IAM 不可达时不执行业务动作，返回明确的依赖不可用错误；仅对事先定义的低风险读取允许使用仍在新鲜度窗口内的缓存，过期后拒绝。不能在远程授权超时后直接放行。

服务身份方面，首先替换所有服务共用的 `INTERNAL_SERVICE_TOKEN`。

- 每个服务有独立工作负载身份，可采用 mTLS 证书配合服务 ACL，或有受众、操作范围和短有效期的服务令牌。
- mTLS 证明调用方持有对应身份凭据；目标服务仍须判断该身份能调用哪些接口。网络通、证书有效，都不等于有任意数据权限。
- 例如 Worker 只能调用资产导入导出相关内部操作；Publisher 无须获得资产内部接口凭据。
- 用户委托的任务同时限制“服务允许的操作”和“原用户允许的数据范围”。任务关联 `task_id`、请求者、站点/租户、资源范围、权限版本及委托有效期；由可信服务签发或通过受保护的任务记录核验，不能让调用方自行扩大 `global` 范围。
- 异步任务无需长期保存浏览器 access token。执行前获取新的短期委托或重新授权；明确权限撤销后排队任务、运行中批次和已生成文件如何处理。长任务按检查点重新确认，不能把创建时授权永久沿用。
- 将 IAM bootstrap 密码只提供给 IAM 初始化环节；数据库使用独立运行账号，迁移账号分离；MinIO 使用受限业务凭据；RabbitMQ 按实际发布/消费权限分离账号。

若采用 OAuth 的证书绑定令牌，需要同时实现令牌与证书绑定验证；单纯启用 HTTPS 或普通 mTLS，并不会自动获得证书绑定令牌的防转用效果。[RFC 8705](https://www.rfc-editor.org/info/rfc8705/)

Docker 测试可以分两层进行。

第一层验证一个 Gateway 访问多个隔离网络。下面只展示网络骨架，**不是完整可运行 Compose，也不是可直接叠加当前文件的 override**；构建、环境变量、数据库、任务链路和健康检查需要一并补齐。

```yaml
services:
  gateway:
    networks: [edge, iam_api, asset_api]
    ports:
      - "127.0.0.1:18080:8080"

  iam-service:
    networks: [iam_api, asset_iam_rpc, iam_db]
    # 不发布宿主端口

  asset-service:
    networks: [asset_api, asset_iam_rpc, asset_db]
    environment:
      IAM_SERVICE_URL: http://iam-service:8081
    # 不发布宿主端口

networks:
  edge:
    driver: bridge
    ipam:
      config: [{subnet: 172.28.10.0/24}]
  iam_api:
    driver: bridge
    internal: true
    ipam:
      config: [{subnet: 172.28.20.0/24}]
  asset_api:
    driver: bridge
    internal: true
    ipam:
      config: [{subnet: 172.28.30.0/24}]
  asset_iam_rpc:
    driver: bridge
    internal: true
    ipam:
      config: [{subnet: 172.28.40.0/24}]
  iam_db:
    internal: true
  asset_db:
    internal: true
```

这些 CIDR 只是示例，使用前必须确认无地址冲突。关键是创建不同网络并限制成员，单独更换 IP 数字没有足够的隔离意义。Gateway 同时加入所需 API 网络后能发起应用代理请求，不代表它应被配置成允许任意 IP 转发的路由器。[Compose 网络配置](https://docs.docker.com/reference/compose-file/networks/)

显式保留 `asset_iam_rpc`，是因为当前资产服务必须访问 IAM。也可以用只开放授权接口的内部代理替代这条直接连接，但必须相应修改 `IAM_SERVICE_URL`。仅把 IAM 和资产放到不同网络而不提供授权路径，结果是资产 API 授权失败。

补齐全项目时，可按以下连接关系扩展：

- Web 只与 Gateway 共享入口网络。
- Gateway 分别与任务 API、治理 API 共享各自 API 网络。
- 任务 API 与 IAM 建立单独授权网络或经过内部授权代理。
- 任务 API/Worker 与资产建立所需内部 API 网络或受限代理入口。
- Publisher/Worker 与 RabbitMQ 共享消息网络；任务 API/Worker 与 MinIO 共享对象网络。
- IAM、资产和任务域各有数据网络及数据库账号；任务迁移进程只进入任务数据网络。

如仍使用同一个 PostgreSQL 容器，可让它加入多个数据网络完成第一阶段验证，但所有业务共用一个 `data_net` 会重新提供业务间直接互访路径。数据库容器加入多个网络也使其成为共享信任点；这不是独立数据库或独立主机故障域的验证。

同一 bridge 网络的成员通常可以访问彼此监听的所有容器端口；`expose` 不是端口 ACL，`internal: true` 也不是应用鉴权或单向防火墙。若服务监听所有接口，公开和内部接口在共同网络上都可能可达；严格隔离应采用不同监听入口、受限代理或网络策略。[Docker bridge 文档](https://docs.docker.com/engine/network/drivers/bridge/)

减少宿主机 `ports` 映射非常重要。当前 PostgreSQL、RabbitMQ 与 MinIO 的映射应在隔离实验配置中移除，管理访问另行提供。否则可能通过宿主机的已发布端口形成替代路径。若确需本机调试，绑定回环地址并验证实际访问范围；不要据此认为宿主机管理员也被网络隔离。[Docker 端口发布说明](https://docs.docker.com/engine/network/port-publishing/)

建议建立独立测试 Compose 项目、独立数据卷和测试账号，并检查最终合并配置；不要直接拆改正在使用的网络与数据。验证 DNS 之外，还要直接针对已知 IP 和 TCP 端口测试，避免把“名称无法解析”误当作完整网络隔离。

第二层验证多个区域 Gateway。增加一个区域间 transit 网络，各区域 Gateway 连接 transit 与自己的业务网络，中央入口只连接 transit 和入口网络；业务服务不直接加入 transit。IAM 流量必须通过被明确允许的入口；可用受限代理为授权链路提供单独的故障注入点。

用 Toxiproxy 在 Gateway→区域入口、服务→IAM、Worker→资产、Worker→RabbitMQ 等 TCP 链路中注入延迟、带宽限制和连接中断。仅拆 subnet 不会模拟 WAN 延迟。需要真正的 IP 丢包、重排或 MTU 测试时，在专用 Linux 网络实验环境增加相应工具；Toxiproxy 是 TCP 代理，不是完整三层网络模拟器。[Toxiproxy 官方仓库](https://github.com/Shopify/toxiproxy)

建议的测试验收如下。表中数值是故障注入样例，不是实测结果或性能承诺。

| 场景 | 核心预期 |
| --- | --- |
| 从入口网络直连数据库、MQ 管理端口和内部 API | 不存在未授权访问路径 |
| 从 Gateway 正常访问各域 API | 路由正确，认证、数据范围和跨服务调用均成功 |
| 仅修改服务 IP，保留 DNS 名称并重建连接 | 服务能通过名称重新连接，不依赖固定容器 IP |
| 客户端伪造身份头、站点头和内部令牌头 | 不能改变已验证身份或扩大访问范围 |
| 令牌篡改、过期、错误 issuer/audience、未知密钥 | 拒绝请求，业务动作未执行 |
| 同一用户切换到未授权部门/站点、猜测对象 ID | 列表、明细、统计、任务和导出均保持隔离 |
| 使用 Publisher 身份调用资产导出 | 即使网络可达也被拒绝 |
| 创建导出任务后撤销用户权限，再执行任务 | 严格符合已定义的任务撤权规则 |
| IAM 链路增加 50/150/500 毫秒延迟或中断 | 观察业务 P95/P99、IAM 授权占比、超时数；无超时自动放行 |
| 区域 A 中断，区域 B 正常 | B 不被 A 的连接、线程/协程或队列占满 |
| IAM 密钥轮换及多副本滚动重启 | 有效旧令牌在预定过渡窗口可用，新令牌可被所有接收方验证 |
| 权限失效事件丢失、重复、乱序 | 能通过版本规则及对账恢复，满足撤权时间上界 |
| Worker 中途断网、消息重投、响应丢失 | 现有幂等、租约与确认机制仍有效，不产生重复写入 |
| 文件上传下载遭遇慢链路 | 超时预算明确，无意外重复执行或权限失效后继续任意下载 |

Docker bridge 主要覆盖单主机网络实验。真实跨主机部署还需验证底层路由、VPN、DNS、MTU、证书域名与链路故障。可在两台机器上通过受控路由连接各自 Compose 环境，或使用适合实际运行环境的编排网络；Docker overlay 跨 Docker 主机使用时需要 Swarm，即使连接的是 standalone 容器，也不是在普通 Compose 中换一个驱动名就完成部署。[Docker overlay 文档](https://docs.docker.com/engine/network/drivers/overlay/)

在 Windows Docker Desktop 的 Linux 容器模式下，Docker 网络位于 Linux VM/WSL2 环境中，还会经过 Desktop 的端口转发路径。因此本机实验应主要从容器内部验证容器间访问，并单独测试宿主与外部访问；它不能代替真实园区或云网络验收。[Docker Desktop 网络说明](https://docs.docker.com/desktop/features/networking/)

建议实施顺序：

1. 梳理访问矩阵，建立独立分网段实验配置；先保持现有实时 IAM 授权，确保业务链路完整。
2. 固定并管理 IAM 签名密钥；拆分数据库、对象存储、MQ 和内部服务凭据；为跨域链路加 TLS/服务身份。
3. 收紧 Gateway 公共与内部路由，增加超时、按域并发隔离、审计；服务端执行细粒度资源权限。
4. 运行断网、延迟、撤权和异步任务用例，测量 IAM 调用对业务延迟的实际贡献。
5. 如数据证明有必要，再引入 JWKS、本地策略和有明确撤权时间上界的缓存；存在独立站点时增加区域 Gateway 和站点资源边界。
6. 在至少两台真实主机或目标云网络中完成最终验收，再讨论生产切换。

2026-10-30 补充：使用 Kubernetes 管理跨网段部署。

如果目标包括多主机调度、自动恢复、弹性伸缩和统一发布，建议将 Kubernetes 纳入正式方案。Compose 多网络主要用于验证连通性和隔离规则；Kubernetes 可以接管工作负载的生命周期，但仍依赖底层网络、存储和应用权限设计。以下为选型与迁移建议，未安装集群或执行迁移。

应先决定集群边界，再选择组件。

| 实际环境 | 建议 | 判断依据 |
| --- | --- | --- |
| 同一机房/VPC 内多个稳定互通子网 | 一个集群，多个节点池 | 可以统一调度，并用节点标签与网络策略限制位置和通信 |
| 同一区域内多个可用区 | 一个跨可用区集群 | 控制面、工作负载和存储都需要按故障域设计 |
| 跨园区、云与本地、链路可能中断 | 各园区独立集群，统一发布管理 | 本地控制面可继续调度，避免把广域网抖动扩大到整个集群；业务能否独立运行仍取决于 IAM、数据库等依赖 |
| 需要按容量在多个集群间自动分配副本 | 多集群调度层 | 原生 kube-scheduler 只处理所属集群；不是安装多个集群后便自动实现全局调度 |

单集群跨可用区是 Kubernetes 官方支持的部署模式；将高延迟或不稳定园区拆成独立集群是本项目的架构建议，不是“任何跨网段都必须多集群”的限制。[Kubernetes 多可用区部署](https://kubernetes.io/docs/setup/best-practices/multiple-zones/)

自动化职责应明确分工：

| 需求 | 对应机制 | 本项目落点 |
| --- | --- | --- |
| 选择运行节点 | kube-scheduler、资源 requests、node affinity | 按允许的站点、容量、数据位置选择节点 |
| 分散副本 | topologySpreadConstraints、反亲和性 | IAM、Gateway、资产 API 的副本分散到节点或可用区 |
| 进程失败或节点故障后的恢复 | Deployment 控制器、探针、节点故障处理 | 在符合约束且有容量的节点重建实例；不是内存状态的在线迁移 |
| API 扩缩容 | HPA 与指标服务/适配器 | 先设 CPU/内存 requests，再根据负载选择指标 |
| Worker 扩缩容 | KEDA RabbitMQ scaler | 根据队列负载调节现有常驻 Worker 的副本数 |
| 内部发现与访问地址 | ClusterIP Service、集群 DNS | 内部服务不依赖固定 Pod IP；替代现有 service-lb 的相应发现/分流职责 |
| 外部入口 | Gateway API 及其控制器/数据面 | 配置域名、TLS、HTTP 路由和外部负载均衡接入 |
| 多环境/多集群发布 | GitOps，例如 Argo CD ApplicationSet | 按环境或集群标签维护应用版本和配置 |

拓扑约束主要影响调度，不保证运行中的实例在标签或负载变化后自动重新均衡；硬性站点约束也意味着该站点容量耗尽时 Pod 可能 Pending。HPA 增加副本不等于增加物理机器，节点扩容还需要独立的节点供给机制。[拓扑分布约束](https://kubernetes.io/docs/concepts/scheduling-eviction/topology-spread-constraints/)、[HPA](https://kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale/)、[节点自动扩容](https://kubernetes.io/docs/concepts/cluster-administration/node-autoscaling/)

对于当前 Worker，优先使用 Deployment 配合 KEDA，保留已有 RabbitMQ 消费、任务租约和幂等机制，不必为了迁移而把每个消息改成 Kubernetes Job。要结合单实例 WORKER_SLOTS、数据库连接预算和任务耗时设定伸缩上限；区分待消费消息、未确认消息和运行中任务，避免长任务执行期间误缩容。Publisher 的 Outbox 积压也需要独立监测，不能只看 RabbitMQ 队列长度。[KEDA RabbitMQ scaler](https://keda.sh/docs/2.21/scalers/rabbitmq-queue/)

Kubernetes 中的隔离方式与 Compose 多 bridge 网络并不一一对应。Namespace 是资源组织和权限作用域，不会自动给服务分配独立物理子网或阻断互访。需要采用支持 NetworkPolicy 的 CNI，先默认拒绝入站/出站，再按前文矩阵放行，并为 DNS 和必要基础设施开放路径。是否使用 overlay、路由或其他网络模式，由实际节点网络决定；节点网、Pod 网、Service 网及 VPN 地址规划需要协调。[NetworkPolicy 官方说明](https://kubernetes.io/docs/concepts/services-networking/network-policies/)

需要业务留在某个园区时，用经过运维控制的节点标签及 node affinity 约束放置；网络访问策略仍需单独配置。标签不是防火墙，逻辑域也不自动等于物理隔离。强互不信任的安全域应评估独立集群。

Gateway API 是路由配置规范，需要实际控制器和数据面才能处理请求。根据最新提交 `7768ab4`，HAProxy 已直接承担公共路由、CORS、错误响应和请求 ID，Go Gateway 只属于 `gateway-rollback` profile。迁移 Kubernetes 应沿用这个职责划分，采用 HAProxy 入口或所选控制器的数据面直接访问业务后端；不要重新把 Go Gateway 加回默认请求链路。切换控制器时必须逐项验证当前入口契约，而非只迁移路径规则。Gateway API 不自动实现业务 IAM，跨集群 Service 访问也需要额外的发现、路由和信任配置。[Gateway API 官方说明](https://gateway-api.sigs.k8s.io/docs/introduction/)

权限仍分成三个层面：Kubernetes RBAC 控制谁能操作 Deployment、Secret 等 Kubernetes API 资源；服务身份与 mTLS 控制内部调用者；业务 IAM 控制用户能访问哪些资产和执行哪些操作。为每个工作负载配置最小权限 ServiceAccount，但仅创建 ServiceAccount 不会让业务 HTTP 接口自动认证；如要使用其令牌或工作负载身份，接收方仍须完成可信验证、受众检查和业务授权。[Kubernetes RBAC](https://kubernetes.io/docs/reference/access-authn-authz/rbac/)

多集群场景中，Argo CD ApplicationSet 可按已注册集群及标签生成发布目标，适合先实现统一版本和配置管理。它不是跨集群容量调度器。确实需要基于容量或集群故障重新分配工作负载时，再评估 Karmada 等多集群调度工具；即使能重建工作负载，数据库复制、对象可用性、入口切换和写入防重复仍须另外设计。[Argo CD 集群生成器](https://argo-cd.readthedocs.io/en/stable/operator-manual/applicationset/Generators-Cluster/)、[Karmada 故障转移](https://karmada.io/docs/userguide/failover/application-failover/)

当前项目可以按以下顺序迁移：

1. 将 Web、IAM、资产、任务 API、Publisher 和 Worker 包装为独立 Deployment，使用 Service DNS；HAProxy 按入口部署方式冗余运行，Go Gateway 继续仅作显式回退。镜像由 CI 构建并推送到节点可访问的镜像仓库。
2. 将现有 iam-migrate、asset-migrate、task-migrate 转成发布阶段的独立 Job。迁移成功再推进相应应用，避免每个业务副本启动都并发修改数据库；迁移仍需幂等和并发保护。Kubernetes 没有与 Compose depends_on 完全等同的启动依赖保证，应用需处理依赖暂不可用。
3. 接入现有 readiness/liveness 与优雅退出。将 Compose 退出预算迁到 terminationGracePeriodSeconds，并计算应用 drain、HTTP 请求、Worker 续租和消息 ACK 的完整时间；当前 Worker 的 75 秒宽限仅作为已有起点，不能保证所有任务自然完成。
4. 配置 requests/limits、NetworkPolicy、Secret 与最小服务账号，先验证固定副本数下的节点故障、滚动发布和权限隔离。IAM 当前已有固定私钥挂载，迁移时保留稳定密钥和副本一致性，并逐步完善轮换。
5. 在观测数据支持后启用 API HPA、Worker KEDA 和扩缩容上限。对 PostgreSQL、RabbitMQ、MinIO 优先保持现有受控数据环境或使用具备明确高可用方案的托管服务/Operator。
6. 通过 GitOps 管理部署；有多个独立园区时再增加多集群分发，最后根据真实需求评估跨集群调度。

StatefulSet 提供稳定的工作负载标识与持久卷关联，不会自动把单实例 PostgreSQL、RabbitMQ 或 MinIO 变成具备正确复制和故障切换的集群。也不能把依赖某台机器本地卷的服务自由调度到另一台机器并假定数据随之移动。[StatefulSet 官方说明](https://kubernetes.io/docs/concepts/workloads/controllers/statefulset/)

本地验证可以继续使用 Docker，通过 kind 创建“一个控制面 + 多个 worker 节点”的集群，安装支持策略的 CNI，验证调度、NetworkPolicy、滚动更新和自动扩缩容。kind 的多个节点容器仍可能共享宿主机与底层网络；贴上 zone 标签只模拟调度域，不能证明真实跨子网连通性或控制面高可用。之后在不同子网的虚拟机/主机上复测 CNI、路由、MTU、存储挂载和网络分区；多园区方案则增加双集群实验。[kind 配置文档](https://kind.sigs.k8s.io/docs/user/configuration/)

2026-10-30 再核对：基于 `7768ab4` 的 HAProxy 跨主机设计。

本次阅读了 `deploy/haproxy/haproxy.cfg`、`compose.yaml`、`scripts/rolling-deploy.ps1`、应用 readiness/退出实现及 10 月 24 日验收摘要。下面是对最新实现的解释和下一阶段设计，没有重新执行验收，也没有改变运行环境。

目前默认请求路径为“客户端 → service-lb/HAProxy → IAM、Asset、Task API、Governance 或 Web”。内部 IAM 调用走 `service-lb:18081`，内部资产调用走 `service-lb:18082`，与公共入口共用同一个 HAProxy 进程。IAM、Asset、Task API、Publisher、Worker 各有两个副本，但它们仍由一个 Docker Engine 上的 Compose 管理；service-lb、数据设施和本地卷没有因此获得主机级冗余。

HAProxy 和 Kubernetes 的“调度”作用于不同对象：前者为请求选择已经存在的后端，后者为待运行的 Pod 选择节点。维持期望副本数、处理节点失联、创建替代 Pod 还涉及 Kubernetes 控制器和 kubelet，不能把所有恢复能力都归给 Scheduler。[HAProxy 健康检查](https://www.haproxy.com/documentation/haproxy-configuration-tutorials/reliability/health-checks/)、[Kubernetes Scheduler](https://kubernetes.io/docs/concepts/scheduling-eviction/kube-scheduler/)

| 事件 | 当前 HAProxy 的作用 | 还需要的生命周期管理 |
| --- | --- | --- |
| 某资产实例不再 ready | 检查失败后将其摘出资产池，向其余可用实例转发 | 恢复进程或重建实例，补回期望容量 |
| 实例退出，但 Docker 主机正常 | 摘除地址；实例重新就绪后可恢复分流 | Docker restart policy 可处理符合策略的进程退出 |
| 实例一直运行但不健康 | 摘除，不负责重启 | Docker healthcheck 本身不等于自动修复；需外部管理或合适的 Kubernetes liveness 策略 |
| 整台应用主机失联 | 只要代理仍存活且有其他可达后端，就能继续分流 | 由控制器在具备容量和依赖条件的其他节点创建替代实例 |
| 业务负载增加 | 在已有池中分配请求 | HPA/KEDA 或其他伸缩系统创建更多实例；必要时另行扩节点 |
| 更新服务版本 | 配合健康状态与排空切换流量 | 当前脚本执行替换；Kubernetes Deployment 可提供声明式滚动控制 |

Docker 的 restart policy 处理进程退出/Daemon 重启等条件，不会因为 HAProxy 将实例标记为 DOWN 就自动在另一台主机创建容器。[Docker restart policy](https://docs.docker.com/engine/containers/start-containers-automatically/)

健康检查也必须区分语义。当前业务 `/health/ready` 检查本服务数据库且在排空时失败，`/health/live` 不探测下游依赖；这一分离应保留。迁移 Kubernetes 时，readiness 控制是否接流量，liveness 失败可触发容器重启。不能把数据库暂时不可达当作必须重启所有应用的理由。[Kubernetes 探针](https://kubernetes.io/docs/concepts/workloads/pods/probes/)

现有 `inter 2s fall 2 rise 2`、1 秒检查超时与应用 7 秒排空等待是本地实验参数。10 月 24 日摘要记录了单次约 3.094 秒的强杀摘流观察，但这不是跨机故障恢复上界。跨网段需要测量探测、DNS、负载均衡配置传播和链路抖动，再重新核对排空窗口。

若近期只部署到少量固定、稳定互通的应用主机，可以先保留 HAProxy + 每主机 Compose，并采用以下逻辑拓扑：

```mermaid
flowchart LR
    U[客户端] --> L[具备接管能力的入口 LB 或 VIP]
    L --> H1[HAProxy A]
    L --> H2[HAProxy B]
    H1 --> A[A 主机业务实例]
    H1 --> B[B 主机业务实例]
    H2 --> A
    H2 --> B
    A --> D[独立规划 HA 的数据库 MQ 对象存储]
    B --> D
```

图中两个 HAProxy 必须落在不同主机/故障域；可以与业务共置，但需要计入共置故障影响。入口可采用托管 LB，或目标网络明确支持的 VIP 接管机制。不能假设不同子网之间可直接使用二层 VIP 漂移；放置两个代理而没有稳定入口和接管机制，也不能保证用户继续访问。

上述共同后端池假设 A/B 是同一逻辑服务、使用一致身份体系且访问同一权威数据或具备正确复制语义。如果各园区拥有独立数据，必须先按经过授权的站点/租户选择区域，再在该区域的等价副本间分流；不能把所有园区实例直接合进一个 round-robin 池。高延迟或不稳定跨园区场景仍优先独立集群/本地数据依赖，并明确中心 IAM 中断时的授权策略。

这条路线需要具体调整：

1. 把现有 Compose 拆成入口、应用节点、数据设施及一次性迁移职责。各应用节点先各放一个 IAM/Asset/Task 等实例，总副本跨主机分散；不要在每台机器复制整份 Compose 后各自生成独立数据库、队列和 IAM 密钥。
2. 当前 resolver 是 `127.0.0.11`，服务记录来自本机 Docker 网络。跨主机要使用可达的私网主机地址/端口、统一 DNS A/SRV 服务发现或其他受控注册机制。HAProxy 的 DNS 发现能跟随记录变化，但不会替代提供记录的注册系统，也不会创建实例。普通 Compose 的同名网络不会自动跨主机连接。[HAProxy DNS 发现](https://www.haproxy.com/documentation/haproxy-configuration-tutorials/proxying-essentials/dns-resolution/)
3. 后端通过绑定指定私网地址的端口或受控容器路由暴露给代理，防火墙只允许对应代理/调用者。IAM、资产内部入口要有稳定且冗余的私网访问地址；公共 HAProxy 与内部服务发现可以分离，防止公共入口故障同时切断所有内部授权。
4. 配置生产 TLS、内部链路加密与服务身份。当前入口只监听 HTTP，数据库连接使用 `sslmode=disable`，MQ 使用 `amqp://`，不能只替换地址便认为已经完成跨安全域部署。
5. 若前置 LB 在 HAProxy 之前终止 TLS，当前 `ssl_fc` 判断及覆盖 X-Forwarded-For 的逻辑需要与可信代理链配套调整；可选择透传 TLS 由 HAProxy 终止，或使用明确受信的转发/PROXY protocol 方案。不要直接信任外部自报的地址/协议头。IAM 的 `TRUSTED_PROXY_CIDRS` 应改成实际受控代理来源，而不是信任所有新网段；这还关系到基于 IP 的登录限流正确性。
6. 将 `web_assets` 的跨版本静态资源保留策略迁到统一对象存储/CDN或明确同步的发布制品。Docker 本地命名卷不会自动跨机器共享。PostgreSQL、RabbitMQ、MinIO 各自设计复制、仲裁、主节点发现及恢复；不要将两个独立 PostgreSQL 写库放进 round-robin。
7. 把本机滚动脚本升级为跨主机发布流程：固定镜像 digest，先验证兼容迁移，逐主机启动新实例，确认其已被实际 HAProxy 池接受，再排空旧实例。保留至少所需健康副本和连接余量；主机失联后的自动补建若有要求，还需外部控制系统。

本机 `scripts/rolling-deploy.ps1` 操作单个 Compose 项目和当前 Docker context。它通过应用排空配合健康检查完成替换，没有实现跨主机持续调度；8 个 server-template 槽位只是当前每服务的发现上限，发布还预留一个临时实例位置。

另外，HAProxy 公共 `/health/ready` 和 `/health/live` 当前都由入口直接返回 200，说明该进程可以处理探测，并不证明其业务池健康。生产应分开监测代理自身存活、每个后端池容量及关键业务路径；不能将一个业务域失败简单转化为所有域共同下线。

若目标明确要求自动补回副本、节点放置、频繁滚动和弹性扩缩，建议直接将 Kubernetes 作为下一阶段编排底座，同时沿用已验证的 HAProxy 入口职责：

- 对外由冗余入口数据面承接流量，选择与实际版本兼容的 Kubernetes 控制器，或为外置 HAProxy 配置受控的 Kubernetes 入口目标。普通 HAProxy 配置文件不会自行监听 Kubernetes API 并跟踪 Pod 生命周期。
- 内部调用改为 Kubernetes Service DNS；通常无需让 Asset→IAM、Worker→Asset 都经过公共 HAProxy。根据控制器实现，外部数据面可以直接选择就绪 Pod，也可以转发到 Service，不应强行保留两层重复后端池。
- Deployment 管理期望副本和滚动更新；把当前 migrate-only 进程变成受控发布 Job；迁移幂等、版本兼容与权限仍由应用及发布流程保障。
- 保留当前固定 IAM 密钥、数据库共享会话/登录限制、业务授权、任务幂等、租约及 ACK 逻辑。HAProxy 或 Kubernetes 不能替代这些正确性保障。
- 将 readiness、liveness、退出预算和资源限制显式配置到工作负载；HTTP 150 秒和 Worker 75 秒是现有 Compose 宽限起点，需纳入 Kubernetes 终止时序复测。
- 根据业务目标设置副本跨节点/区域分布、资源 requests、网络策略及 HPA/KEDA。控制面和数据设施也必须满足故障域与容量要求，不能仅迁移 YAML 就宣称高可用。

少量固定节点并接受人工或脚本修复时，HAProxy + Compose 仍是合理选择。自动修复和持续调度的需求越强，自建脚本需要补齐的控制逻辑越多，采用 Kubernetes 的收益也越明确。无论选哪条路线，下一轮应增加代理节点故障、整台应用主机失联、内部 IAM 入口故障、跨网段 DNS/链路异常以及存储接管测试；现有单机验收不能替代这些场景。
