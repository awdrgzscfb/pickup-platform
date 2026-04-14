# Pickup Platform

独立提卡平台（与发卡网解耦）。

当前业务规则：

- 档位只定义 `数量`（例如 5 条、10 条、20 条）
- 提取码绑定档位
- 用户核销提取码时，系统按 FIFO 从库存池扣对应数量
- 用户可选导出类型：`CPA` / `SUB2AI`
- 默认下载单文件；可选 `pack=zip` 下载压缩包
- 提取码核销状态和日志在后台实时可见

## 运行

```bash
docker compose up -d --build
docker compose logs -f --tail=200
```

默认端口映射在 `docker-compose.yml`，你可以改成自己的端口（如 `19091:8080`）。

## 后台流程

1. 登录 `/admin/login`
2. 创建档位（填写代码、名称、数量）
3. 导入提取码（文本或文件）
4. 导入固定格式原始内容到库存池（JSON数组 / JSON对象 / JSONL）

## 前台流程

1. 用户输入提取码
2. 选择导出类型（CPA / SUB2AI）
3. 下载文件后自动核销提取码并扣库存

## 健康检查

```bash
curl -I http://127.0.0.1:8080/health
```
