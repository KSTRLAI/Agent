using System.Text.Json;
using System.Text.Json.Serialization;

namespace Violoop.Core;

public sealed class ChatMessage
{
    public string Role { get; set; } = "user";
    public string Text { get; set; } = "";
    public DateTimeOffset At { get; set; } = DateTimeOffset.Now;
    public bool WithScreen { get; set; }
}

public sealed class Conversation
{
    public string? DeviceId { get; set; }           // conversation id on the device
    public string Title { get; set; } = "New chat";
    public List<ChatMessage> Messages { get; set; } = new();
    public DateTimeOffset Updated { get; set; } = DateTimeOffset.Now;
}

public sealed class HistoryFile
{
    public int Schema { get; set; } = 1;
    public List<Conversation> Conversations { get; set; } = new();
}

/// <summary>
/// Local chat history in %LOCALAPPDATA%\Violoop\history.json. Writes are atomic
/// (temp file + File.Replace keeping history.json.bak), so a crash, power loss or
/// an app update can never leave a half-written or empty history. Updates never
/// touch this folder.
/// </summary>
public sealed class HistoryStore
{
    static readonly JsonSerializerOptions Json = new()
    {
        WriteIndented = true,
        PropertyNamingPolicy = JsonNamingPolicy.CamelCase,
        DefaultIgnoreCondition = JsonIgnoreCondition.WhenWritingNull,
    };
    readonly string _path;
    readonly object _lock = new();
    public HistoryFile Data { get; private set; } = new();
    public int MaxConversations { get; set; } = 200;

    public HistoryStore(string path)
    {
        _path = path;
        Directory.CreateDirectory(Path.GetDirectoryName(path)!);
        Data = Load();
    }

    HistoryFile Load()
    {
        foreach (var p in new[] { _path, _path + ".bak" })
        {
            try
            {
                if (File.Exists(p))
                {
                    var d = JsonSerializer.Deserialize<HistoryFile>(File.ReadAllText(p), Json);
                    if (d is not null) return d;
                }
            }
            catch (JsonException)
            {
                // corrupt: keep it for inspection and fall back to the backup
                try { File.Copy(p, p + ".corrupt-" + DateTime.Now.ToString("yyyyMMddHHmmss"), true); } catch (IOException) { }
            }
        }
        return new HistoryFile();
    }

    public void Save()
    {
        lock (_lock)
        {
            if (Data.Conversations.Count > MaxConversations)
                Data.Conversations = Data.Conversations.OrderByDescending(c => c.Updated).Take(MaxConversations).ToList();
            var tmp = _path + ".tmp";
            using (var f = new FileStream(tmp, FileMode.Create, FileAccess.Write, FileShare.None))
            {
                JsonSerializer.Serialize(f, Data, Json);
                f.Flush(flushToDisk: true);
            }
            if (File.Exists(_path)) File.Replace(tmp, _path, _path + ".bak", ignoreMetadataErrors: true);
            else File.Move(tmp, _path);
        }
    }

    public Conversation Current()
    {
        lock (_lock)
        {
            var c = Data.Conversations.OrderByDescending(x => x.Updated).FirstOrDefault();
            if (c is null) { c = new Conversation(); Data.Conversations.Add(c); }
            return c;
        }
    }

    public Conversation NewConversation()
    {
        lock (_lock)
        {
            var c = new Conversation();
            Data.Conversations.Add(c);
            return c;
        }
    }
}
