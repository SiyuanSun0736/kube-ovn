# VPC NAT 网关同 VIP 多活方案

基线为 `qiniu/kube-ovn` 的 `7niu-release-1.15`，提交 `198e37dff805382021a5230fbc5d074311f5a590`。第 1 至 6 节描述设计目标和验收标准，地址用于举例。第 7 节给出本次实现的启用方式。

## 1. 建议拓扑

同一个公网 VIP 由两台或多台健康节点同时通告 `/32`。每节点一个网关 Pod，各副本装同一套 `stateless-nft` 正反向规则。公网侧由上游 BGP ECMP 选节点，VPC 侧由 OVN 选择可服务网关的 LAN 下一跳。两侧可以独立选路。覆盖 IPv4 南北向 FIP 和 TCP/UDP 端口 DNAT，保留真实客户端地址。FIP 的双向地址改写和 DNAT 应答的源端口恢复都算在范围内。

| 对象 | 节点 A | 节点 B |
|---|---|---|
| 网关 `eth0`，接 VPC | `10.20.0.11` | `10.20.0.12` |
| 网关 `lo`，可同时持有 | `203.0.113.80/32`、`203.0.113.81/32` | 同左 |
| 网关 `net1`，独立 veth | `169.254.100.2/30` | `169.254.100.6/30` |
| host veth，Pod 默认下一跳 | `169.254.100.1/30` | `169.254.100.5/30` |
| `.80` 的公网出口 | `bond0.2001` | `bond0.2001` |
| `.81` 的公网出口 | `bond0.2002` | `bond0.2002` |

`net1` 使用纯 Linux veth pair。host 端留在根网络命名空间，作为三层接口直接参与内核路由。只有 VPC 侧 `eth0` 接入 OVN。每对 veth 从专用、无冲突的地址池分配独立 `/30`。Pod 到后端和 VPC 目的网段的路由走 `eth0`，公网默认路由走 `net1`。公网下一跳的 ARP 由对应 host VLAN 接口完成。每个通告该 VIP 的节点都要具备该 WAN 的上游可达性，且上游应接受该节点发出的 VIP 源地址。

## 2. 两条业务流怎样跨节点返回

| 业务 | 客户端发往 | 节点 A 的 Pod 交给后端 | 后端回包经过节点 B 的 Pod 后 |
|---|---|---|---|
| FIP | `203.0.113.80` | 目的改为 `10.20.0.80`，源仍是客户端 | 源从 `10.20.0.80` 恢复为 `203.0.113.80` |
| TCP DNAT | `203.0.113.81:443` | 目的改为 `10.20.0.81:8443`，源仍是客户端 | 源从 `10.20.0.81:8443` 恢复为 `203.0.113.81:443` |

FIP 后端主动访问公网时也按同一反向映射出网。DNAT 依据协议、后端源 IP 和源端口识别回包，匹配该三元组的其他公网流量同样会被改写。因此发布端口须由对应服务独占，同一反向三元组只能还原一个公网身份。FIP 独占整个后端地址和 VIP，禁止与 DNAT 在后端 IP 或公网 VIP 上重叠。校验范围覆盖共用这组回程下一跳的全部映射。

单后端 DNAT 可直接使用固定映射。多后端 DNAT 使用源码已有的确定性散列，所有副本须有相同的后端集合、顺序、种子和槽表。仅网关节点切换、后端和映射稳定时，跨网关续传才有依据。删除后端或改变映射可能让已有连接落到不同后端，须安排排空或接受重连。首轮建议先验收单后端，再开启多后端。VPC 内发卡仍涉及有状态规则，单独划定访问策略，不计入此次跨节点续传承诺。

## 3. host 和 VPC 各管哪段路由

**公网入向。** 每个节点对本地可服务 VIP 安装 `VIP/32 via 本地 Pod 传输 IP dev host-veth`。VIP 只绑定在 Pod 的 `lo`，host 保持转发语义。在通用 WAN 默认路由前设置目的 VIP 的专用查表规则，或将同一条 `/32` 写入所有可能命中的表。若上游按一般直连地址发 ARP，应先落实到节点下一跳的 `/32` 路由交付。

**公网出向。** Pod 完成源地址还原后，host 按 `iif host-veth + from VIP/32` 选 WAN 表，每张表具备到本 WAN 公网网关的直连路由和经该网关的默认路由。以下是节点 A 应具备的路由语义，表名仅作示例。

```text
Pod default       via 169.254.100.1 dev net1
host to-VIP 表    203.0.113.80/32 via 169.254.100.2 dev veth-gwa
host to-VIP 表    203.0.113.81/32 via 169.254.100.2 dev veth-gwa
host 出口规则     iif veth-gwa from 203.0.113.80/32 lookup wan2001
host 出口规则     iif veth-gwa from 203.0.113.81/32 lookup wan2002
```

两端检查 IPv4 forwarding、MTU、`rp_filter` 和 FORWARD 策略，按 veth、VIP 和 WAN 显式放行所需方向。host 的 MASQUERADE 规则应排除这一流量。非对称路径上的 host、OVN ACL 和上游防火墙都要能放行单方向可见的业务包，尤其是从节点 B 首次出现的 TCP 应答。转发正确性不依赖 Pod mark 跨命名空间传递。

**VPC 回程。** 在目标 VPC 的逻辑路由器下发策略，仅让目标为公网的映射流量进入可服务网关集合。FIP 按后端 `/32` 匹配，DNAT 按后端源 IP、协议和源端口匹配。示例中 TCP 源 `10.20.0.81:8443` 到公网时，下一跳集合为 `10.20.0.11`、`10.20.0.12`。优先保留 VPC 互通、Service、管理网及租户自定义内网路由，策略须覆盖后端实际使用的网关。内网对端核对源地址保护和有状态 ACL。仅有到 VIP 的目的路由无法匹配目的为公网客户端的后端应答。

## 4. 基线代码与改动位置

| 基线源码入口 | 当前行为 | 多活改动 |
|---|---|---|
| `pkg/controller/vpc_nat_gateway.go` 的 `genNatGwStatefulSet`、`getNatGwPod`，`pkg/util/vpc_nat_gateway.go` 的 `GenNatGwPodAnnotations` | 单副本、单 Pod 查询、模板写入同一个 LAN IP，外网默认路由取 external subnet gateway | 一个逻辑网关管理多个实例，按节点强制反亲和，按实例分配独立 LAN IP。初始化、规则增删、重放、状态和清理均按 Pod UID 执行。继续用一个 EIP 对象持有公网地址 |
| 网关公网侧的 Multus NAD 和 CNI | 现有常规 veth 分支在创建链路后将 host 端加入 OVS | 为 `net1` 选用 Kube-OVN CNI 的三层 veth 模式，由它通过 Linux netlink 完成 ADD、CHECK、DEL。该 NAD 直接选用此插件，跳过 OVS 端口、OVN 逻辑端口及其清理流程 |
| `pkg/controller/vpc_nat_gw_eip.go` 的 `createEipInPod`、`dist/images/vpcnatgateway/nat-gateway.sh` 的 `add_eip` | 把 EIP 配到外网口，发送 GARP，并可重设默认路由 | 新模式把公网 EIP 作为独立受管的 `lo /32` 集合，隔离已有 Service VIP 的 `vip_addr_sync` 清理范围。CNI 持有 Pod 默认路由，删除和重放使用同一归属模型 |
| 同一脚本的 `stateless_init`、`stateless_fip_add_rule`、`stateless_dnat_add_rule`，`pkg/controller/nat_gateway_stateless.go` | 已有按入出接口的 notrack、FIP 双向映射、端口正反向映射和反向冲突校验 | 保留 `eth0/net1` 角色，按网关生成版本化规则快照，各副本安装并读回正反向表。补跨类型冲突校验及误入有状态 fallback 的测试 |
| `pkg/speaker/node_route_eip.go` 的 `hasNatGwPodOnLocalNode`、`syncNodeRouteEIPs` | 按固定 `-0` Pod 判断节点，结合 EIP Ready、BGP 注解及可选 TC redirect | 事件处理和周期对账统一按本节点实例、VIP 和生效版本宣告。routed-veth 走内核 `/32` 路由，对该 VIP 排除旧 TC redirect，同时清理残留映射 |
| `pkg/controller/nft_dnat.go` 的 `natGwVipRouteNextHops` | 已有按网关 LAN 下一跳收集并处理 Service VIP 目的路由的逻辑 | 复用实例枚举思路，另建后端公网回程策略。以 VPC 接口的实际 LAN 地址为下一跳，按映射筛选就绪实例 |

### `net1` 的创建和清理

- **ADD** 按 NAD 预留 `/30`，创建一对 veth，将一端移入 Pod 网络命名空间并命名为 `net1`。配置两端地址、MTU 和 Pod 默认路由。用网络名、sandbox ID 和接口名记录链路归属，重复 ADD 核对并复用已有链路。
- **CHECK** 通过 netlink 核对 veth 对端、地址、MTU 和 Pod 默认下一跳。节点 agent 单独对账 host 的 VIP `/32` 和 WAN 策略路由。
- **DEL** 按 sandbox 归属删除 host 端并回收租约。即使 Pod 网络命名空间已经消失也能清理，迟到的旧 DEL 只能回收旧实例的资源。

## 5. 就绪、撤路与切换

1. 控制器为每个 `(网关、VIP、Pod UID)` 记录期望版本和实际安装版本。一个 VIP 有多个发布端口时，版本覆盖该 VIP 的全部规则。节点检查 veth、双向路由、WAN 邻居可达性和本地数据面，再报告该实例可用。
2. 先发布可用实例的 VPC 回程下一跳，确认策略已生效，再由每个可服务节点宣告相同 `/32`。上游须开启等价多路径并在转发表看到多个不同的节点下一跳。一个副本装载失败时，只摘除该副本承载的受影响映射。BFD 用于邻接失效，Pod 或 WAN 故障另由本地探测触发摘除。
3. 计划下线先撤该节点的 VIP BGP 路径并摘除对应 VPC 下一跳，保留旧转发规则直至两侧收敛，最后回收路由、规则、veth 和租约。突然失效时两侧分别收敛，记录中断窗口。若同 VIP 的部分端口失效且无法单独对外撤路，该节点撤整个 VIP。
4. 规则重建先同步候选副本再纳入下一跳。公网身份或后端发生不兼容变更时，同 VIP 先撤出旧版本并等待两侧收敛，再启用新版本，允许短暂维护窗口。先用独立测试 VIP 验证，再按 VIP 迁移。回滚时先撤新路径和新回程策略，确认旧网关规则、原有路由和上游通告恢复后再释放新资源。

## 6. 双节点验收

| 场景 | 通过标准 |
|---|---|
| 同 VIP 真多活 | 上游 FIB 同时显示 A、B，各自实际承载连接。VPC 侧也看到两个有效 LAN 下一跳 |
| 强制请求进 A、应答出 B，再对调 | FIP 双向 IP、DNAT TCP/UDP 双向端口均符合映射，后端看到真实客户端，公网抓包无传输 IP、LAN IP 泄漏。已有 TCP 连接在映射稳定时可继续传输 |
| 公网 veth 独立性 | 创建、重建和删除实例，核对 `net1` 的 host 对端始终是独立三层接口，OVSDB 中该对端的 Interface 和 Port 记录数均为零。重建后旧 `/30` 可回收，新实例仍可收发 FIP 与 DNAT 流量 |
| 两个 VIP 分走两个 WAN | 两节点分别核验实际出口、报文源 IP 和邻居表。公网网关只在 host 的对应 VLAN 上解析，Pod 的邻居是 host veth |
| 仅 Pod 不可服务、仅一个 WAN 不可达、整节点失联 | 各自记录上游 FIB 与 VPC 下一跳的摘除时间、首个成功新连接和旧连接重传间隔。健康节点持续承接对应 VIP，互不相关 VIP 的路径保持可用 |
| ICMP 和 MTU | 对 FIP 同时抓 `net1`、`eth0` 和后端，验证 echo request 真到后端，echo reply 在另一网关恢复 FIP。DNAT 用已发布端口探测，单独记录 VIP 本地应答。另测需分片、ICMP 错误引用报文和 PMTU，按实测声明支持范围 |
| 重建与冲突 | 删除并重建 Pod 后，对账清掉旧 veth、`/32`、策略和 TC 映射。冲突的反向绑定在发布前被拒绝，既有映射继续服务。检查内网互访与其他端口仍沿原路由 |

## 7. 启用公网 routed veth 接入

在网关 Pod 所在命名空间创建独立传输 NAD，每个网关预留一个未被占用的 IPv4 `/30`。在候选节点安装本版本的 `kube-ovn` CNI 二进制。公网 EIP 继续从原有 external subnet 分配。传输 NAD 单独使用，避免将其注册为其他 Kube-OVN Subnet 的 provider。

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: gw-a-transit
  namespace: kube-system
spec:
  config: |
    {"cniVersion":"1.0.0","name":"gw-a-transit","type":"kube-ovn",
     "routedVeth":{"cidr":"169.254.100.0/30","mtu":1500}}
```

在 `VpcNatGateway.metadata.annotations` 设置下列键。增删或切换该注解会更新 StatefulSet 模板并重建 Pod，已有网关应安排切换窗口。控制器与网关脚本需使用同一版实现。

```yaml
ovn.kubernetes.io/nat-gw-routed-nad: gw-a-transit
```

示例中 Kube-OVN CNI 在 host 端配置 `169.254.100.1/30`，Pod 的 `net1` 使用 `.2/30`。网关脚本用 `lo:ko-eip` 标记公网地址。当前代码实现的是单实例公网附件及 EIP 生命周期，第 3 节的 host VIP `/32`、WAN 表和回程策略需要单独配置。节点 BGP 通告、多副本就绪和故障摘除属于上述多活设计，启用此注解仅切换接口。
