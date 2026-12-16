using System.Net.Http.Json;
using System.Net.WebSockets;
using System.Runtime.CompilerServices;
using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;

namespace Violoop.Core;

public sealed record ChatEvent(string Type, JsonObject Data)
{
    public string? Text => Data["text"]?.GetValue<string>();
    public string? ConversationId => Data["conversation_id"]?.GetValue<string>();
    public JsonObject? Plan => Data["plan"] as JsonObject;
}

/// <summary>Incremental parser for the device's text/event-stream ("data: {json}\n\n").</summary>
public sealed class SseParser
{
    readonly StringBuilder _buf = new();

    public IEnumerable<JsonObject> Feed(string chunk)
    {
        _buf.Append(chunk.Replace("\r\n", "\n"));
        while (true)
        {
            var s = _buf.ToString();
            int i = s.IndexOf("\n\n", StringComparison.Ordinal);
            if (i < 0) yield break;
            _buf.Remove(0, i + 2);
            var data = new StringBuilder();
            foreach (var line in s[..i].Split('\n'))
                if (line.StartsWith("data:", StringComparison.Ordinal)) data.Append(line.AsSpan(5).TrimStart());
            if (data.Length == 0) continue;
            JsonObject? obj = null;
            try { obj = JsonNode.Parse(data.ToString()) as JsonObject; } catch (JsonException) { }
            if (obj is not null) yield return obj;
        }
    }
}

/// <summary>Talks to violoopd over the USB network link (default http://10.55.0.1:8765).</summary>
public sealed class DeviceClient : IDisposable
{
    readonly HttpClient _http;
    public Uri BaseUri { get; private set; }
    public string? Token { get; set; }

    public DeviceClient(string baseUrl, HttpClient? http = null)
    {
        BaseUri = new Uri(baseUrl.TrimEnd('/') + "/");
        _http = http ?? new HttpClient { Timeout = Timeout.InfiniteTimeSpan };
    }

    public void SetBase(string baseUrl) => BaseUri = new Uri(baseUrl.TrimEnd('/') + "/");

    HttpRequestMessage Req(HttpMethod m, string path, object? body = null)
    {
        var r = new HttpRequestMessage(m, new Uri(BaseUri, path));
        if (Token is { Length: > 0 }) r.Headers.Authorization = new("Bearer", Token);
        if (body is not null) r.Content = JsonContent.Create(body);
        return r;
    }

    public async Task<JsonObject?> GetJsonAsync(string path, CancellationToken ct = default)
    {
        using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        cts.CancelAfter(TimeSpan.FromSeconds(8));
        using var resp = await _http.SendAsync(Req(HttpMethod.Get, path), cts.Token);
        resp.EnsureSuccessStatusCode();
        return JsonNode.Parse(await resp.Content.ReadAsStringAsync(cts.Token)) as JsonObject;
    }

    public async Task<JsonObject?> PostJsonAsync(string path, object? body = null, CancellationToken ct = default)
    {
        using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        cts.CancelAfter(TimeSpan.FromSeconds(15));
        using var resp = await _http.SendAsync(Req(HttpMethod.Post, path, body ?? new { }), cts.Token);
        var text = await resp.Content.ReadAsStringAsync(cts.Token);
        if (!resp.IsSuccessStatusCode)
        {
            string detail = text;
            try { detail = JsonNode.Parse(text)?["detail"]?.ToString() ?? text; } catch (JsonException) { }
            throw new HttpRequestException(detail);
        }
        return JsonNode.Parse(text) as JsonObject;
    }

    public Task<JsonObject?> StatusAsync(CancellationToken ct = default) => GetJsonAsync("api/status", ct);
    public Task<JsonObject?> ApproveAsync(string planId) => PostJsonAsync("api/plan/approve", new { plan_id = planId });
    public Task<JsonObject?> StopAsync() => PostJsonAsync("api/plan/stop");

    /// <summary>POST /api/chat and yield meta / token / done / error events as they stream in.</summary>
    public async IAsyncEnumerable<ChatEvent> ChatAsync(string text, string? conversationId, bool act, bool includeScreen,
        [EnumeratorCancellation] CancellationToken ct = default)
    {
        var body = new { text, conversation_id = conversationId, mode = act ? "act" : "chat", include_screen = includeScreen, origin = "notch" };
        using var resp = await _http.SendAsync(Req(HttpMethod.Post, "api/chat", body), HttpCompletionOption.ResponseHeadersRead, ct);
        resp.EnsureSuccessStatusCode();
        await using var stream = await resp.Content.ReadAsStreamAsync(ct);
        using var reader = new StreamReader(stream, Encoding.UTF8);
        var parser = new SseParser();
        var buf = new char[4096];
        int n;
        while ((n = await reader.ReadAsync(buf.AsMemory(), ct)) > 0)
            foreach (var obj in parser.Feed(new string(buf, 0, n)))
                yield return new ChatEvent(obj["type"]?.GetValue<string>() ?? "", obj);
    }

    Uri WsUri(string pathAndQuery)
    {
        var b = new UriBuilder(new Uri(BaseUri, pathAndQuery)) { Scheme = BaseUri.Scheme == "https" ? "wss" : "ws" };
        if (Token is { Length: > 0 }) b.Query = (b.Query.TrimStart('?') + "&token=" + Uri.EscapeDataString(Token)).TrimStart('&');
        return b.Uri;
    }

    /// <summary>Keeps /ws/events open (reconnecting with backoff) and forwards every event.</summary>
    public async Task RunEventsAsync(Action<JsonObject> onEvent, Action<bool> onConnected, CancellationToken ct)
    {
        var delay = TimeSpan.FromSeconds(1);
        while (!ct.IsCancellationRequested)
        {
            using var ws = new ClientWebSocket();
            ws.Options.KeepAliveInterval = TimeSpan.FromSeconds(15);
            try
            {
                using var connectCts = CancellationTokenSource.CreateLinkedTokenSource(ct);
                connectCts.CancelAfter(TimeSpan.FromSeconds(5));
                await ws.ConnectAsync(WsUri("ws/events?client=notch"), connectCts.Token);
                onConnected(true);
                delay = TimeSpan.FromSeconds(1);
                var buf = new byte[64 * 1024];
                var msg = new MemoryStream();
                while (ws.State == WebSocketState.Open && !ct.IsCancellationRequested)
                {
                    var r = await ws.ReceiveAsync(buf, ct);
                    if (r.MessageType == WebSocketMessageType.Close) break;
                    msg.Write(buf, 0, r.Count);
                    if (!r.EndOfMessage) continue;
                    try { if (JsonNode.Parse(msg.ToArray()) is JsonObject o) onEvent(o); } catch (JsonException) { }
                    msg.SetLength(0);
                }
            }
            catch (Exception e) when (e is WebSocketException or OperationCanceledException or HttpRequestException) { }
            onConnected(false);
            if (ct.IsCancellationRequested) break;
            try { await Task.Delay(delay, ct); } catch (OperationCanceledException) { break; }
            delay = TimeSpan.FromSeconds(Math.Min(15, delay.TotalSeconds * 2));
        }
    }

    /// <summary>Opens /ws/voice for one utterance. Send 16 kHz mono s16le PCM, then call EndAsync.</summary>
    public async Task<VoiceStream> OpenVoiceAsync(string origin, CancellationToken ct = default)
    {
        var ws = new ClientWebSocket();
        await ws.ConnectAsync(WsUri($"ws/voice?origin={Uri.EscapeDataString(origin)}"), ct);
        return new VoiceStream(ws);
    }

    public void Dispose() => _http.Dispose();
}

public sealed class VoiceStream : IAsyncDisposable
{
    readonly ClientWebSocket _ws;
    readonly SemaphoreSlim _send = new(1, 1);
    internal VoiceStream(ClientWebSocket ws) => _ws = ws;

    public async Task SendPcmAsync(ReadOnlyMemory<byte> pcm)
    {
        if (_ws.State != WebSocketState.Open) return;
        await _send.WaitAsync();
        try { await _ws.SendAsync(pcm, WebSocketMessageType.Binary, true, CancellationToken.None); }
        finally { _send.Release(); }
    }

    /// <summary>Signals end of speech and returns the final transcript.</summary>
    public async Task<string> EndAsync(CancellationToken ct = default)
    {
        await _send.WaitAsync(ct);
        try { await _ws.SendAsync(Encoding.UTF8.GetBytes("{\"type\":\"end\"}"), WebSocketMessageType.Text, true, ct); }
        finally { _send.Release(); }
        var buf = new byte[16 * 1024];
        var r = await _ws.ReceiveAsync(buf, ct);
        if (r.MessageType != WebSocketMessageType.Text) return "";
        return JsonNode.Parse(Encoding.UTF8.GetString(buf, 0, r.Count))?["text"]?.GetValue<string>() ?? "";
    }

    public async Task CancelAsync()
    {
        if (_ws.State != WebSocketState.Open) return;
        try { await _ws.SendAsync(Encoding.UTF8.GetBytes("{\"type\":\"cancel\"}"), WebSocketMessageType.Text, true, CancellationToken.None); }
        catch (WebSocketException) { }
    }

    public async ValueTask DisposeAsync()
    {
        try { if (_ws.State == WebSocketState.Open) await _ws.CloseAsync(WebSocketCloseStatus.NormalClosure, "", CancellationToken.None); }
        catch (WebSocketException) { }
        _ws.Dispose();
    }
}
