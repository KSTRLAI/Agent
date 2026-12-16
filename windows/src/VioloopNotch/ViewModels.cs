using System.ComponentModel;
using System.Runtime.CompilerServices;
using System.Text.Json.Nodes;

namespace Violoop.Notch;

public abstract class Observable : INotifyPropertyChanged
{
    public event PropertyChangedEventHandler? PropertyChanged;
    protected void Set<T>(ref T field, T value, [CallerMemberName] string? name = null)
    {
        if (EqualityComparer<T>.Default.Equals(field, value)) return;
        field = value;
        PropertyChanged?.Invoke(this, new PropertyChangedEventArgs(name));
        if (name == nameof(MessageVm.Meta)) Raise("HasMeta");
    }
    protected void Raise(string name) => PropertyChanged?.Invoke(this, new PropertyChangedEventArgs(name));
}

public sealed class MessageVm : Observable
{
    string _text = "", _meta = "";
    public string Role { get; init; } = "user";
    public bool IsUser => Role == "user";
    public string Text { get => _text; set => Set(ref _text, value); }
    public string Meta { get => _meta; set => Set(ref _meta, value); }
    public bool HasMeta => !string.IsNullOrEmpty(_meta);
}

public sealed class StepVm : Observable
{
    string _status = "pending";
    bool _active;
    public int Index { get; init; }
    public string Number => (Index + 1).ToString("00");
    public string Description { get; init; } = "";
    public string Status { get => _status; set { Set(ref _status, value); Raise(nameof(StatusLabel)); } }
    public bool IsActive { get => _active; set => Set(ref _active, value); }
    public string StatusLabel => _status switch
    {
        "running" => "RUNNING", "done" => "DONE", "failed" => "FAILED", "skipped" => "SKIPPED", _ => "QUEUED",
    };

    public static List<StepVm> FromPlan(JsonObject plan)
    {
        var list = new List<StepVm>();
        if (plan["steps"] is JsonArray steps)
            for (int i = 0; i < steps.Count; i++)
                list.Add(new StepVm
                {
                    Index = i,
                    Description = steps[i]?["description"]?.GetValue<string>() ?? steps[i]?["action"]?.GetValue<string>() ?? "",
                    Status = steps[i]?["status"]?.GetValue<string>() ?? "pending",
                });
        return list;
    }
}
