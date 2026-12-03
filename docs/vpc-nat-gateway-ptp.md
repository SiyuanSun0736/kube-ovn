# VPC NAT 网关：创建不分配 IP 的 net1

适用于已启用 Multus 和 VPC NAT 网关的集群。先确认所有可能承载网关的节点都已安装本 PR 镜像提供的 `/opt/cni/bin/ptp`。上游 v1.9.1 的原版 `ptp` 不能省略 IPAM。

## 创建 NAD 和外部 Subnet

以下示例在已有的 `kube-system` 命名空间创建 NAD。将 YAML 保存为 `natgw-ptp.yaml`，按环境替换示例外网地址段后执行 `kubectl apply -f natgw-ptp.yaml`。

```yaml
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: natgw-ptp
  namespace: kube-system
spec:
  config: |
    {"cniVersion":"1.0.0","name":"natgw-ptp","type":"ptp"}
---
apiVersion: kubeovn.io/v1
kind: Subnet
metadata:
  name: natgw-external
spec:
  provider: natgw-ptp.kube-system
  cidrBlock: 192.0.2.0/24
  gateway: 192.0.2.1
```

NAD 不带 `ipam` 时，网关 Pod 不会从该 Subnet 占用地址，地址只留给 EIP 分配；NAD 带 `ipam` 时仍按原逻辑为 Pod 分配。升级前创建的无 IPAM `ptp` 网关会被重建一次，其 Pod 之前占用的外网地址随之释放。

`provider` 的格式是 `<NAD 名称>.<NAD 命名空间>`。Subnet 的 `cidrBlock` 和 `gateway` 描述外部网络；它们不是 veth 两端的互联地址，`ptp` 不会据此为 `net1` 配置地址或默认路由。

## 在网关中引用

创建 `VpcNatGateway` 时，保留实际的 `vpc`、内网 `subnet` 和 `lanIp`，在 `spec` 中加入以下字段。`externalSubnets` 引用 **Subnet 名称**，不是 NAD 名称。

```yaml
spec:
  externalSubnets:
    - natgw-external
  noDefaultEIP: true
```

网关的外部接入模式只由 `externalSubnets` 第一个 Subnet 的 NAD 类型决定：`ptp` 走 routed-veth，其余走 macvlan 路径，不需要 controller 参数或网关注解。列表中后续的 Subnet 不会挂到网关 Pod，也不参与模式判断；列表为空时使用默认的 `ovn-vpc-external-network`，模式由它的 NAD 决定。`ovn.kubernetes.io/vpc_nat_gw_external_attachment_mode` 由 controller 写到网关 Pod 上，在 `VpcNatGateway` 上设置无效。

网关 Pod 就绪后，在业务流程配置地址之前运行：

```sh
kubectl -n <网关命名空间> exec <网关Pod> -- ip -br link show dev net1
kubectl -n <网关命名空间> exec <网关Pod> -- ip -4 addr show dev net1
kubectl -n <网关命名空间> exec <网关Pod> -- ip -4 route show dev net1
```

预期 `net1` 为 `UP`，没有 `inet` 地址或 IPv4 路由。另一端是节点上的 veth，不需要创建 TAP 或网桥。Pod 重建后会得到新的 veth；后配的互联地址、路由和其他业务配置需要由网关侧重新下发。

## 多副本 PTP 网关的计划内删除

多副本 routed-veth 网关使用节点 Speaker 时，Controller 生成的 Pod 模板包含 `ovn.kubernetes.io/nat-gw-planned-drain: "true"`。正常删除一个副本时，Speaker 收到该节点上的 Pod 变更便重新计算 VIP 的 BGP 通告。在旧 Pod 退出前，保留已有的 TC 重定向和该 Pod 的宿主机 EIP 路由；其他节点仍可通告同一个 VIP。网关容器的 `preStop` 等待 15 秒，Pod 终止宽限期为 20 秒。这个等待是给上游转发表收敛的时间，不是交换机已完成撤路的确认。

**升级 Controller 请安排维护窗口。** 新 Controller 首次对账时，会自动更新尚无排空注解的存量多副本 PTP 网关（使用节点 Speaker）的 StatefulSet，并触发滚动重建，无需手动删除 Pod。不同网关的滚动可能重叠。首轮被替换的旧 Pod 宽限期仍为 0，没有 `preStop`，可能中断新连接。

升级前先确认副本在不同节点，且能分别独立承接 VIP 流量。滚动期间不要仅以 Pod `Ready` 判断接管完成：它不代表该节点已通告 VIP 或完成 DNAT 规则回放。验收时应同时观察上游 VIP `/32` 下一跳、两侧 WAN 的 SYN 和连续新建 DNAT 连接的结果。强制删除、节点掉电和故障副本上的既有 NAT 会话不在本机制的保障范围内。

**调整副本数也要区分两种情况。** 在上述配置下，`1 ↔ 2` 会改变排空注解和 Pod 模板，除了创建或删除副本，还会重建保留的副本，应安排维护窗口。`2 → 3` 等不跨越单副本边界的变更，若只改 `VpcNatGateway.spec.replicas`，当前 Controller 不会仅凭副本数变化更新 StatefulSet。请核对 StatefulSet 的实际副本数，不要把 CR 更新成功视为扩容完成。
