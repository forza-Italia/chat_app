#!/usr/bin/env python3
"""
AI 助手 - Claude 风格界面
"""

from flask import Flask, render_template, request, Response, jsonify, stream_with_context
import requests
import json
import os
import sys
import subprocess
from pathlib import Path
from datetime import datetime
import base64

app = Flask(__name__)
app.config['MAX_CONTENT_LENGTH'] = 16 * 1024 * 1024

API_KEY = os.getenv('OPENROUTER_API_KEY')

if not API_KEY:
    print("❌ 错误：未设置 OPENROUTER_API_KEY 环境变量")
    sys.exit(1)

# OpenRouter 需要的站点信息，防止区域限制
SITE_URL = os.getenv('SITE_URL', 'https://ai-assistant.local')
SITE_NAME = os.getenv('SITE_NAME', 'AI Assistant')

DEFAULT_WORK_DIR = os.path.expanduser('~/work')
os.makedirs(DEFAULT_WORK_DIR, exist_ok=True)

user_project_paths = {}

MODELS = {
    "claude-4-sonnet": "anthropic/claude-sonnet-4",
    "claude-4-opus": "anthropic/claude-opus-4",
    "claude-3.5-sonnet": "anthropic/claude-3.5-sonnet",
    "gpt-4o": "openai/gpt-4o",
    "gpt-4o-mini": "openai/gpt-4o-mini",
    "deepseek-chat": "deepseek/deepseek-chat",
    "deepseek-r1": "deepseek/deepseek-r1",
    "deepseek-coder-v2": "deepseek/deepseek-coder"
}

conversations = {}
active_requests = {}


def get_current_time():
    now = datetime.now()
    weekdays = ['星期一', '星期二', '星期三', '星期四', '星期五', '星期六', '星期日']
    weekday = weekdays[now.weekday()]
    return f"当前时间: {now.strftime('%Y年%m月%d日')} {weekday} {now.strftime('%H:%M:%S')}"


def web_search(query):
    try:
        url = "https://api.duckduckgo.com/"
        params = {'q': query, 'format': 'json', 'no_html': 1, 'skip_disambig': 1}
        response = requests.get(url, params=params, timeout=10)
        data = response.json()
        results = []
        if data.get('AbstractText'):
            results.append(f"摘要: {data['AbstractText']}")
        for topic in data.get('RelatedTopics', [])[:5]:
            if 'Text' in topic:
                results.append(topic['Text'])
        return "\n".join(results) if results else "未找到相关结果"
    except Exception as e:
        return f"搜索失败: {str(e)}"


def read_file(filepath, session_id='default'):
    try:
        work_dir = user_project_paths.get(session_id, DEFAULT_WORK_DIR)
        full_path = os.path.join(work_dir, filepath)
        if not os.path.exists(full_path):
            return f"错误: 文件不存在 {full_path}"
        with open(full_path, 'r', encoding='utf-8') as f:
            content = f.read()
        return f"文件内容 ({filepath}):\n```\n{content}\n```"
    except Exception as e:
        return f"读取文件失败: {str(e)}"


def write_file(filepath, content, session_id='default'):
    try:
        work_dir = user_project_paths.get(session_id, DEFAULT_WORK_DIR)
        full_path = os.path.join(work_dir, filepath)
        parent = os.path.dirname(full_path)
        if parent:
            os.makedirs(parent, exist_ok=True)
        with open(full_path, 'w', encoding='utf-8') as f:
            f.write(content)
        return f"成功写入文件: {full_path}"
    except Exception as e:
        return f"写入文件失败: {str(e)}"


def list_files(directory=".", session_id='default'):
    try:
        work_dir = user_project_paths.get(session_id, DEFAULT_WORK_DIR)
        full_path = os.path.join(work_dir, directory)
        if not os.path.exists(full_path):
            return f"错误: 目录不存在 {full_path}"
        items = []
        for item in sorted(os.listdir(full_path)):
            item_path = os.path.join(full_path, item)
            if os.path.isdir(item_path):
                items.append(f"📁 {item}/")
            else:
                size = os.path.getsize(item_path)
                items.append(f"📄 {item} ({size} bytes)")
        return f"目录 {directory} (项目路径: {work_dir}):\n" + "\n".join(items)
    except Exception as e:
        return f"列出文件失败: {str(e)}"


def execute_command(command, cwd=None, session_id='default'):
    try:
        work_dir = user_project_paths.get(session_id, DEFAULT_WORK_DIR)
        work_path = os.path.join(work_dir, cwd) if cwd else work_dir
        dangerous_commands = ['rm -rf /', 'dd if=', 'mkfs', ':(){:|:&};:']
        if any(cmd in command for cmd in dangerous_commands):
            return "错误: 检测到危险命令，已拒绝执行"
        result = subprocess.run(command, shell=True, cwd=work_path, capture_output=True, text=True, timeout=30)
        output = f"命令: {command}\n工作目录: {work_path}\n返回码: {result.returncode}\n"
        if result.stdout:
            output += f"标准输出:\n{result.stdout}\n"
        if result.stderr:
            output += f"错误输出:\n{result.stderr}\n"
        return output
    except subprocess.TimeoutExpired:
        return "错误: 命令执行超时（30秒）"
    except Exception as e:
        return f"执行命令失败: {str(e)}"


TOOLS = {
    "get_current_time": {"function": get_current_time, "description": "获取当前日期和时间", "parameters": []},
    "web_search": {"function": web_search, "description": "搜索网络信息", "parameters": ["query"]},
    "read_file": {"function": read_file, "description": "读取文件内容", "parameters": ["filepath", "session_id"]},
    "write_file": {"function": write_file, "description": "写入文件内容", "parameters": ["filepath", "content", "session_id"]},
    "list_files": {"function": list_files, "description": "列出目录文件", "parameters": ["directory", "session_id"]},
    "execute_command": {"function": execute_command, "description": "执行系统命令", "parameters": ["command", "cwd", "session_id"]}
}


def parse_tool_calls(message):
    import re
    tool_calls = []
    pattern = r'<tool>(.*?)</tool>'
    matches = re.findall(pattern, message, re.DOTALL)
    for match in matches:
        try:
            tool_data = json.loads(match.strip())
            tool_calls.append(tool_data)
        except:
            continue
    return tool_calls


def execute_tools(tool_calls, session_id='default'):
    results = []
    for tool_call in tool_calls:
        tool_name = tool_call.get('name')
        params = tool_call.get('parameters', {})
        if tool_name in TOOLS:
            tool_func = TOOLS[tool_name]['function']
            try:
                if 'session_id' in TOOLS[tool_name]['parameters']:
                    params['session_id'] = session_id
                result = tool_func(**params)
                results.append({'tool': tool_name, 'result': result})
            except Exception as e:
                results.append({'tool': tool_name, 'result': f"错误: {str(e)}"})
    return results


def build_api_messages(history):
    """转换消息格式，确保 API 兼容"""
    api_messages = []
    for msg in history:
        role = msg.get('role')
        content = msg.get('content')
        if role == 'system':
            api_messages.append({"role": "system", "content": content})
        elif role == 'assistant':
            api_messages.append({"role": "assistant", "content": content})
        elif role == 'user':
            if isinstance(content, str):
                api_messages.append({"role": "user", "content": content})
            elif isinstance(content, list):
                has_image = any(item.get('type') == 'image_url' for item in content)
                if has_image:
                    api_messages.append({"role": "user", "content": content})
                else:
                    text_parts = [item.get('text', '') for item in content if item.get('type') == 'text']
                    api_messages.append({"role": "user", "content": "\n".join(text_parts)})
            else:
                api_messages.append({"role": "user", "content": str(content)})
    return api_messages


@app.route('/')
def index():
    return render_template('index.html', models=MODELS, default_work_dir=DEFAULT_WORK_DIR)


@app.route('/api/models')
def get_models():
    return jsonify(MODELS)


@app.route('/api/project/set', methods=['POST'])
def set_project_path():
    data = request.json
    session_id = data.get('session_id', 'default')
    project_path = data.get('project_path', '')
    if not project_path:
        return jsonify({"success": False, "error": "项目路径不能为空"})
    expanded_path = os.path.expanduser(project_path)
    if not os.path.exists(expanded_path):
        return jsonify({"success": False, "error": f"路径不存在: {expanded_path}"})
    if not os.path.isdir(expanded_path):
        return jsonify({"success": False, "error": f"不是有效的目录: {expanded_path}"})
    user_project_paths[session_id] = expanded_path
    return jsonify({"success": True, "project_path": expanded_path})


@app.route('/api/project/get', methods=['POST'])
def get_project_path():
    data = request.json
    session_id = data.get('session_id', 'default')
    project_path = user_project_paths.get(session_id, DEFAULT_WORK_DIR)
    return jsonify({"project_path": project_path})


@app.route('/api/chat/stream', methods=['POST'])
def chat_stream():
    data = request.json
    message = data.get('message', '')
    model_key = data.get('model', 'claude-4-sonnet')
    session_id = data.get('session_id', 'default')
    images = data.get('images', [])

    model = MODELS.get(model_key, MODELS['claude-4-sonnet'])
    print(f"[MODEL] session={session_id} model_key={model_key} model={model}", flush=True)

    if session_id not in conversations:
        conversations[session_id] = []

    history = conversations[session_id]

    if not history:
        project_path = user_project_paths.get(session_id, DEFAULT_WORK_DIR)
        current_time = get_current_time()
        system_prompt = f"""你是一个功能强大的 AI 助手，可以帮助用户完成各种任务。

{current_time}

当前项目路径: {project_path}

你可以使用以下工具：
1. get_current_time() - 获取当前日期和时间
2. web_search(query) - 搜索网络信息
3. read_file(filepath) - 读取文件内容
4. write_file(filepath, content) - 写入文件
5. list_files(directory) - 列出目录文件
6. execute_command(command, cwd) - 执行命令

当需要使用工具时，请以以下格式返回：
<tool>{{"name": "tool_name", "parameters": {{"param1": "value1"}}}}</tool>

重要：当用户问时间、日期、星期几时，必须调用 get_current_time() 工具获取准确的当前时间！"""
        history.append({"role": "system", "content": system_prompt})

    # 构建用户消息
    valid_images = [img for img in images if img.startswith('data:image')]
    if valid_images:
        user_content = []
        if message:
            user_content.append({"type": "text", "text": message})
        for img_data in valid_images:
            user_content.append({"type": "image_url", "image_url": {"url": img_data}})
        history.append({"role": "user", "content": user_content})
    else:
        history.append({"role": "user", "content": message})

    request_id = f"{session_id}_{len(history)}"
    active_requests[request_id] = {"cancelled": False}

    def generate():
        try:
            # 关键：OpenRouter 要求这些头来绕过区域限制
            headers = {
                "Authorization": f"Bearer {API_KEY}",
                "Content-Type": "application/json",
                "HTTP-Referer": SITE_URL,
                "X-Title": SITE_NAME,
            }
            max_iterations = 5
            iteration = 0

            while iteration < max_iterations:
                if active_requests.get(request_id, {}).get("cancelled"):
                    yield f"data: {json.dumps({'content': chr(10)+chr(10)+'⏹️ 已停止生成'})}\n\n"
                    yield f"data: {json.dumps({'done': True})}\n\n"
                    break

                iteration += 1
                api_messages = build_api_messages(history)

                payload = {
                    "model": model,
                    "messages": api_messages,
                    "max_tokens": 4096,
                    "temperature": 0.7,
                    "stream": True
                }

                print(f"[API] iteration={iteration} model={model} msgs={len(api_messages)}", flush=True)

                full_response = ""
                try:
                    resp = requests.post(
                        "https://openrouter.ai/api/v1/chat/completions",
                        headers=headers,
                        json=payload,
                        stream=True,
                        timeout=120
                    )

                    if resp.status_code != 200:
                        error_body = ""
                        try:
                            error_body = resp.text
                            error_json = json.loads(error_body)
                            error_msg = error_json.get('error', {}).get('message', error_body)
                        except:
                            error_msg = error_body

                        print(f"[API ERROR] status={resp.status_code} body={error_body}", flush=True)

                        # 如果是区域限制，尝试不带 provider 前缀
                        if resp.status_code == 403 and 'region' in error_msg.lower():
                            yield f"data: {json.dumps({'content': f'⚠️ 模型 {model} 在当前区域不可用，请尝试其他模型（如 deepseek-chat）'})}\n\n"
                        else:
                            yield f"data: {json.dumps({'content': f'❌ API 错误 ({resp.status_code}): {error_msg}'})}\n\n"
                        yield f"data: {json.dumps({'done': True})}\n\n"
                        return

                    for line in resp.iter_lines():
                        if active_requests.get(request_id, {}).get("cancelled"):
                            yield f"data: {json.dumps({'content': chr(10)+chr(10)+'⏹️ 已停止生成'})}\n\n"
                            yield f"data: {json.dumps({'done': True})}\n\n"
                            return
                        if line:
                            line = line.decode('utf-8')
                            if line.startswith('data: '):
                                data_str = line[6:]
                                if data_str.strip() == '[DONE]':
                                    break
                                try:
                                    chunk = json.loads(data_str)
                                    if 'choices' in chunk and len(chunk['choices']) > 0:
                                        delta = chunk['choices'][0].get('delta', {})
                                        content = delta.get('content', '')
                                        if content:
                                            full_response += content
                                            yield f"data: {json.dumps({'content': content})}\n\n"
                                    # 检查是否有错误
                                    if 'error' in chunk:
                                        err_msg = chunk['error'].get('message', str(chunk['error']))
                                        yield f"data: {json.dumps({'content': f'\\n\\n❌ {err_msg}'})}\n\n"
                                        yield f"data: {json.dumps({'done': True})}\n\n"
                                        return
                                except json.JSONDecodeError:
                                    continue

                    tool_calls = parse_tool_calls(full_response)
                    if tool_calls:
                        tool_results = execute_tools(tool_calls, session_id)
                        for result in tool_results:
                            result_msg = f"\n\n🔧 工具执行: {result['tool']}\n{result['result']}\n"
                            yield f"data: {json.dumps({'content': result_msg})}\n\n"
                        history.append({"role": "assistant", "content": full_response})
                        tool_result_text = "\n".join([r['result'] for r in tool_results])
                        history.append({"role": "user", "content": f"工具执行结果:\n{tool_result_text}\n\n请基于这些结果继续回复用户。"})
                        continue
                    else:
                        history.append({"role": "assistant", "content": full_response})
                        yield f"data: {json.dumps({'done': True})}\n\n"
                        break

                except requests.exceptions.Timeout:
                    yield f"data: {json.dumps({'content': '❌ 请求超时，请重试'})}\n\n"
                    yield f"data: {json.dumps({'done': True})}\n\n"
                    break
                except requests.exceptions.ConnectionError as e:
                    yield f"data: {json.dumps({'content': f'❌ 连接错误: {str(e)}'})}\n\n"
                    yield f"data: {json.dumps({'done': True})}\n\n"
                    break
                except Exception as e:
                    print(f"[ERROR] {str(e)}", flush=True)
                    yield f"data: {json.dumps({'error': str(e)})}\n\n"
                    break
        finally:
            if request_id in active_requests:
                del active_requests[request_id]

    return Response(stream_with_context(generate()), mimetype='text/event-stream',
                    headers={'Cache-Control': 'no-cache', 'X-Accel-Buffering': 'no'})


@app.route('/api/chat/cancel', methods=['POST'])
def cancel_chat():
    data = request.json
    session_id = data.get('session_id', 'default')
    for request_id in list(active_requests.keys()):
        if request_id.startswith(session_id):
            active_requests[request_id]["cancelled"] = True
    return jsonify({"success": True})


@app.route('/api/clear', methods=['POST'])
def clear_history():
    data = request.json
    session_id = data.get('session_id', 'default')
    if session_id in conversations:
        conversations[session_id] = []
    return jsonify({"success": True})


@app.route('/api/debug/test', methods=['POST'])
def debug_test():
    """调试接口：测试 OpenRouter API 连接"""
    data = request.json
    model_key = data.get('model', 'claude-4-sonnet')
    model = MODELS.get(model_key, MODELS['claude-4-sonnet'])

    headers = {
        "Authorization": f"Bearer {API_KEY}",
        "Content-Type": "application/json",
        "HTTP-Referer": SITE_URL,
        "X-Title": SITE_NAME,
    }

    payload = {
        "model": model,
        "messages": [{"role": "user", "content": "Hi, just testing. Reply with 'OK'."}],
        "max_tokens": 10,
        "stream": False
    }

    try:
        resp = requests.post(
            "https://openrouter.ai/api/v1/chat/completions",
            headers=headers,
            json=payload,
            timeout=30
        )
        return jsonify({
            "status": resp.status_code,
            "headers_sent": {
                "HTTP-Referer": SITE_URL,
                "X-Title": SITE_NAME,
                "Authorization": f"Bearer {API_KEY[:10]}..."
            },
            "response": resp.json() if resp.status_code == 200 else resp.text
        })
    except Exception as e:
        return jsonify({"error": str(e)})


if __name__ == '__main__':
    print("🚀 启动 AI 助手...")
    print(f"🔑 API Key: {API_KEY[:20]}...")
    print(f"📁 默认工作目录: {DEFAULT_WORK_DIR}")
    print(f"🌐 Site URL: {SITE_URL}")
    print(f"📛 Site Name: {SITE_NAME}")
    print("📍 访问 http://localhost:5000")
    print("\n💡 如果遇到区域限制错误，请尝试：")
    print("   export SITE_URL='https://your-domain.com'")
    print("   export SITE_NAME='Your App Name'")
    app.run(host='0.0.0.0', port=5000, debug=True)
