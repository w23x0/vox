"""用官方 anthropic / openai Python SDK 打 Vox 的 /v1/models、/v1/models/{id}（两种格式按 anthropic-version 头分）。
不需要任何厂商密钥：profile 全是 echo，其中两个借 upstream 声明去查模型目录，好看到目录字段。

准备（任意目录）：
    uv venv venv && VIRTUAL_ENV=$PWD/venv uv pip install anthropic openai
    cat > tenants.json <<'EOF2'
    {"tenants":[{"id":"local","profiles":{
     "echo":{"driver":"echo"},
     "fake-qwen":{"driver":"echo","config":{"upstream":"alibaba-cn/qwen-flash"}},
     "fake-old":{"driver":"echo","config":{"upstream":"alibaba-cn/qwen-turbo"}}}}]}
    EOF2
    go run ./cmd/vox -addr 127.0.0.1:18080 -config tenants.json -token-file ./token &
运行：
    venv/bin/python -I gateway/compatgw/testdata/models_sdk.py http://127.0.0.1:18080 "$(cat token)"

2026-12-06 用 anthropic 2.17.0 / openai 3.65.0 跑过，全部断言通过。目录里 alibaba-cn/qwen-flash 标了 deprecated、
qwen-turbo 查不到——断言跟着目录走，目录更新后这两项可能要改。
"""

import sys

import anthropic
import openai

base, tok = sys.argv[1], sys.argv[2]
c = anthropic.Anthropic(base_url=base, api_key=tok)

page = c.models.list()
ids = [m.id for m in page.data]
assert ids == ["echo", "fake-old", "fake-qwen"], ids
assert page.has_more is False and page.first_id == "echo" and page.last_id == "fake-qwen", page
echo, qwen = page.data[0], page.data[2]
assert echo.type == "model" and echo.display_name == "echo" and echo.lifecycle == "active" and echo.created_at.year == 1970, echo
assert echo.max_input_tokens is None and echo.max_tokens is None and echo.capabilities is None, echo
assert qwen.display_name != "fake-qwen" and qwen.max_input_tokens and qwen.max_tokens and qwen.created_at.year > 2000, qwen

assert [m.id for m in c.models.list(limit=1)] == ids  # SDK 按 last_id 自动翻页
assert [m.id for m in c.models.list(before_id="fake-qwen", limit=1).data] == ["fake-old"]
assert [m.id for m in c.models.list(lifecycle=["deprecated"]).data] == [m.id for m in page.data if m.lifecycle == "deprecated"]
assert [m.id for m in c.models.list(lifecycle=["retired"]).data] == []

m = c.models.retrieve("fake-qwen")
assert isinstance(m, anthropic.types.ModelInfo) and m.id == "fake-qwen" and m.display_name == qwen.display_name, m
assert [m.id for m in c.beta.models.list().data] == ids and c.beta.models.retrieve("echo").id == "echo"

for name, fn, exc in [
    ("unknown model", lambda: c.models.retrieve("nope"), anthropic.NotFoundError),
    ("bad cursor", lambda: c.models.list(after_id="nope"), anthropic.BadRequestError),
    ("bad limit", lambda: c.models.list(limit=0), anthropic.BadRequestError),
    ("workspace", lambda: c.models.list(workspace_id="wrkspc_x"), anthropic.BadRequestError),
    ("bad key", lambda: anthropic.Anthropic(base_url=base, api_key="wrong").models.list(), anthropic.AuthenticationError),
]:
    try:
        fn()
    except exc as e:
        print(f"{name}: {type(e).__name__} {e.status_code}")
    else:
        raise AssertionError(f"{name}: no error")

# 同一路径，OpenAI SDK 拿到的仍是 OpenAI 格式。
o = openai.OpenAI(base_url=base + "/v1", api_key=tok)
assert [m.id for m in o.models.list()] == ids
assert o.models.retrieve("fake-qwen").owned_by == "vox"
try:
    o.models.retrieve("nope")
except openai.NotFoundError as e:
    assert e.code == "model_not_found", e
else:
    raise AssertionError("openai unknown model: no error")
print("ok")
