// Minimal client for any OpenAI-compatible server: Ollama, llama.cpp, vLLM, LM Studio.
const auth = (key) => (key ? { authorization: `Bearer ${key}` } : {});

async function failure(res) {
  const body = (await res.text().catch(() => '')).slice(0, 400);
  return new Error(`The model server answered ${res.status}. ${body}`);
}

export async function* sse(body) {
  const decoder = new TextDecoder();
  let buffer = '';
  for await (const chunk of body) {
    buffer += decoder.decode(chunk, { stream: true });
    let end;
    while ((end = buffer.indexOf('\n')) >= 0) {
      const line = buffer.slice(0, end).trim();
      buffer = buffer.slice(end + 1);
      if (line.startsWith('data:')) yield line.slice(5).trim();
    }
  }
  if (buffer.trim().startsWith('data:')) yield buffer.trim().slice(5).trim();
}

export async function complete({ config, messages, tools, signal, onText }) {
  let res;
  try {
    res = await fetch(`${config.url}/chat/completions`, {
      method: 'POST',
      headers: { 'content-type': 'application/json', ...auth(config.apiKey) },
      body: JSON.stringify({ model: config.model, messages, tools, stream: true }),
      signal,
    });
  } catch (error) {
    if (signal?.aborted) throw error;
    throw new Error(`The host can't reach its model server at ${config.url}. Is it running?`);
  }
  if (!res.ok) throw await failure(res);

  let content = '';
  const calls = [];
  for await (const data of sse(res.body)) {
    if (data === '[DONE]') break;
    const event = JSON.parse(data);
    if (event.error) throw new Error(event.error.message ?? 'The model server reported an error.');
    const delta = event.choices?.[0]?.delta;
    if (!delta) continue;
    if (delta.content) { content += delta.content; onText?.(delta.content); }
    for (const part of delta.tool_calls ?? []) {
      // Some servers send every parallel call with index 0 and a fresh id.
      let call = calls.find((c) => c.index === (part.index ?? 0) && (!part.id || c.id === part.id));
      if (!call) {
        call = { index: part.index ?? 0, id: part.id || `call_${calls.length}_${Date.now()}`, name: '', args: '' };
        calls.push(call);
      }
      if (part.function?.name) call.name = part.function.name;
      if (part.function?.arguments) call.args += part.function.arguments;
    }
  }
  return { content, calls };
}

export async function transcribe({ config, wav }) {
  const form = new FormData();
  form.append('file', new Blob([wav], { type: 'audio/wav' }), 'speech.wav');
  form.append('model', config.voiceModel);
  form.append('response_format', 'json');
  const res = await fetch(config.voiceUrl, {
    method: 'POST', headers: auth(config.apiKey), body: form, signal: AbortSignal.timeout(60_000),
  });
  if (!res.ok) throw await failure(res);
  return String((await res.json()).text ?? '').trim();
}

export async function listModels(config) {
  const res = await fetch(`${config.url}/models`, { headers: auth(config.apiKey), signal: AbortSignal.timeout(4000) });
  if (!res.ok) throw await failure(res);
  return ((await res.json()).data ?? []).map((m) => m.id);
}
