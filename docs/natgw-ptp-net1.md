# 网关 Pod 的 PTP 传输接口（单副本）

新建 `VpcNatGateway` 时可在 `spec` 中设置 `ptpNad`，值是**网关 Pod 所在命名空间**里已存在的 NAD 名称。未设置时沿用原外网接入方式。此字段不可原地更改；不要对承载业务的网关做原地切换。

```yaml
# VpcNatGateway 的 spec 片段。其余 VPC、LAN 和调度配置沿用现场值。
ptpNad: natgw-ptp-wz252
```

运维为此网关独占预留 NAD 和地址，按需要用现有 `spec.selector` 绑定节点。示例 NAD 的 `spec.config`：

```json
{"cniVersion":"0.4.0","name":"natgw-ptp-wz252","type":"ptp","ipMasq":false,"ipam":{"type":"static","addresses":[{"address":"169.254.173.2/30","gateway":"169.254.173.1"}],"routes":[{"dst":"0.0.0.0/0"}]}}
```

节点安装 Multus、ptp 和 static。controller 只引用 NAD，不修改 NAD、不分配传输 IP。Multus 在 sandbox ADD 时调用插件创建 `net1`；DEL 后由插件清理 veth。不要在运行期间更改或删除正在使用的 NAD，也不要让多个 Pod 复用同一组固定地址。

`externalSubnets` 仍描述公网 EIP 子网，不能替代 `ptpNad`。本阶段不在此接口配置 EIP，不支持通过它提供公网 NAT、BGP 或双活。测试时不要打开网关 BGP sidecar 或绑定业务 EIP；不要在用户静态路由中另设默认路由。

## 验收

1. 检查 Pod 的 Multus `network-status`：`<namespace>/<ptpNad>` 对应 `net1`；Pod 默认路由走传输网关，Service 和 VPC 明细路由仍走内网。
2. 在调度节点取得当前 CRI sandbox 的 netns（例如 containerd 的 `crictl inspectp` 返回 `info.pid`，则使用 `/proc/<pid>/ns/net`）。以下命令只读。`ovs-vsctl list-ports` 或 OVSDB 查询应确认 **peer 不在任何 OVS bridge**，不能把 OVSDB 连接失败当作验证通过。

```bash
peer=$(hack/natgw-ptp-peer "$SANDBOX_NETNS") || exit 1
ip -d link show dev "$peer"
# OVSDB 查询必须成功；结果应为空。
ovs-vsctl --columns=name find Interface "name=$peer"
```

3. 删除测试 Pod；确认旧 sandbox 的链路已消失。StatefulSet 重建后，使用新 Pod UID 对应的 sandbox 再运行上述检查。peer 名称和 ifindex 均不是持久身份。
4. 在有 root 权限及 `iproute2`、`ping`、`nsenter`、Python 3、`ptp`、`static` 的 Linux 构建机上，可运行 `CNI_PATH=/opt/cni/bin test/ptp-net1/lifecycle.sh`。它在独立 host netns 中运行两轮真实 CNI ADD、探测和 DEL；不部署到集群，也不替代 Multus 集群验收。
