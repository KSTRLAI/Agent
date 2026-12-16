using System.Collections.ObjectModel;
using System.IO;
using System.Net.Http;
using System.Text.Json.Nodes;
using System.Windows;
using System.Windows.Controls;
using System.Windows.Input;
using System.Windows.Interop;
using System.Windows.Media;
using System.Windows.Shapes;
using System.Windows.Threading;
using Violoop.Core;

namespace Violoop.Notch;

public partial class NotchWindow : Window
{
    // ---- geometry (DIPs) -----------------------------------------------------
    const double CollapsedW = 200, CollapsedH = 32, CollapsedR = 14;
    const double HoverW = 214, HoverH = 34;
    const double ListeningW = 250;
    const double ExpandedW = 580, ExpandedH = 520, ExpandedR = 30;

    readonly AppSettings _settings;
    readonly DeviceClient _device;
    readonly HistoryStore _history;
    readonly UpdateService _updates;
    readonly ObservableCollection<MessageVm> _messages = new();
    readonly ObservableCollection<StepVm> _steps = new();
    readonly CancellationTokenSource _cts = new();
    readonly VoiceCapture _voice = new();
    VoiceStream? _voiceStream;
    string _voiceOrigin = "notch";
    Conversation _conv;
    JsonObject? _plan;
    bool _expanded, _hover, _busy, _connected;
    DispatcherTimer? _updateTimer;

    // spring animation state: width, height, radius
    double _w = CollapsedW, _h = CollapsedH, _r = CollapsedR, _vw, _vh, _vr;
    double _tw = CollapsedW, _th = CollapsedH, _tr = CollapsedR;
    TimeSpan _lastFrame;
    bool _animating;

    public NotchWindow(AppSettings settings, HistoryStore history, UpdateService updates, string? startupNotice)
    {
        InitializeComponent();
        _settings = settings;
        _history = history;
        _updates = updates;
        _device = new DeviceClient(settings.DeviceUrl) { Token = settings.DeviceToken };
        MessagesList.ItemsSource = _messages;
        StepsList.ItemsSource = _steps;
        ScreenToggle.IsChecked = settings.IncludeScreen;
        _conv = _history.Current();
        foreach (var m in _conv.Messages) _messages.Add(new MessageVm { Role = m.Role, Text = m.Text, Meta = m.WithScreen ? "WITH SCREEN" : "" });
        RefreshEmpty();

        Loaded += (_, _) => OnLoaded(startupNotice);
        _updates.Changed += () => Dispatcher.BeginInvoke(RenderUpdate);
        _voice.Chunk += OnVoiceChunk;
        _voice.SilenceAfterSpeech += () => Dispatcher.BeginInvoke(() => _ = StopVoiceAsync(send: true));
    }

    // =========================================================================
    // window placement, hotkey, startup
    // =========================================================================
    void OnLoaded(string? notice)
    {
        PlaceAtTopCenter();
        SystemEvents_DisplayChanged();
        var hwnd = new WindowInteropHelper(this).Handle;
        // tool window: no taskbar button, no Alt-Tab entry
        Native.SetWindowLong(hwnd, Native.GWL_EXSTYLE,
            (Native.GetWindowLong(hwnd, Native.GWL_EXSTYLE) | Native.WS_EX_TOOLWINDOW) & ~Native.WS_EX_APPWINDOW);
        // Ctrl+Alt+Space toggles the notch from anywhere
        Native.RegisterHotKey(hwnd, 1, Native.MOD_CONTROL | Native.MOD_ALT | Native.MOD_NOREPEAT, Native.VK_SPACE);
        HwndSource.FromHwnd(hwnd)?.AddHook(WndProc);

        _ = _device.RunEventsAsync(evt => Dispatcher.BeginInvoke(() => OnDeviceEvent(evt)),
                                   ok => Dispatcher.BeginInvoke(() => SetConnected(ok)), _cts.Token);

        _ = CheckUpdatesAsync();
        _updateTimer = new DispatcherTimer { Interval = TimeSpan.FromHours(Math.Max(1, _settings.UpdateCheckHours)) };
        _updateTimer.Tick += (_, _) => _ = CheckUpdatesAsync();
        _updateTimer.Start();

        if (notice is not null) ShowNotice(notice);
    }

    void SystemEvents_DisplayChanged() =>
        Microsoft.Win32.SystemEvents.DisplaySettingsChanged += (_, _) => Dispatcher.BeginInvoke(PlaceAtTopCenter);

    void PlaceAtTopCenter()
    {
        Left = SystemParameters.PrimaryScreenWidth / 2 - Width / 2;
        Top = 0;
    }

    IntPtr WndProc(IntPtr hwnd, int msg, IntPtr wParam, IntPtr lParam, ref bool handled)
    {
        if (msg == Native.WM_HOTKEY && wParam.ToInt32() == 1)
        {
            if (_expanded) Collapse(); else Expand();
            handled = true;
        }
        return IntPtr.Zero;
    }

    protected override void OnClosed(EventArgs e)
    {
        _cts.Cancel();
        _voice.Dispose();
        Native.UnregisterHotKey(new WindowInteropHelper(this).Handle, 1);
        _history.Save();
        base.OnClosed(e);
    }

    // =========================================================================
    // notch <-> panel morph (one element, spring physics like the Dynamic Island)
    // =========================================================================
    public void Expand()
    {
        if (_expanded) return;
        _expanded = true;
        Expanded.Visibility = Visibility.Visible;
        Body.Cursor = Cursors.Arrow;
        Show();
        Activate();
        Native.SetForegroundWindow(new WindowInteropHelper(this).Handle);
        Retarget();
        Dispatcher.BeginInvoke(() => Input.Focus(), DispatcherPriority.Input);
        RenderUpdate();
    }

    public void Collapse()
    {
        if (!_expanded) return;
        _expanded = false;
        Body.Cursor = Cursors.Hand;
        Retarget();
        _history.Save();
    }

    void Retarget()
    {
        if (_expanded) { _tw = ExpandedW; _th = ExpandedH; _tr = ExpandedR; }
        else if (_voice.Active) { _tw = ListeningW; _th = HoverH; _tr = CollapsedR; }
        else if (_hover) { _tw = HoverW; _th = HoverH; _tr = CollapsedR; }
        else { _tw = CollapsedW; _th = CollapsedH; _tr = CollapsedR; }
        Collapsed.Visibility = _expanded ? Visibility.Collapsed : Visibility.Visible;
        MiniWave.Visibility = _voice.Active ? Visibility.Visible : Visibility.Collapsed;
        MiniDot.Visibility = _voice.Active ? Visibility.Collapsed : Visibility.Visible;
        if (!_animating)
        {
            _animating = true;
            _lastFrame = TimeSpan.Zero;
            CompositionTarget.Rendering += OnFrame;
        }
    }

    void OnFrame(object? sender, EventArgs e)
    {
        var now = ((RenderingEventArgs)e).RenderingTime;
        double dt = _lastFrame == TimeSpan.Zero ? 1 / 60.0 : Math.Min(0.033, (now - _lastFrame).TotalSeconds);
        if (dt <= 0) return;
        _lastFrame = now;
        // under-damped spring: a little overshoot on open, snappier on close
        double k = _expanded ? 210 : 320, c = _expanded ? 21 : 30;
        Step(ref _w, ref _vw, _tw, k, c, dt);
        Step(ref _h, ref _vh, _th, k, c, dt);
        Step(ref _r, ref _vr, _tr, k, c, dt);

        Notch.Width = Math.Max(40, _w) + 20; // + ears
        Notch.Height = Math.Max(20, _h);
        Body.CornerRadius = new CornerRadius(0, 0, _r, _r);
        double open = Math.Clamp((_h - CollapsedH) / (ExpandedH - CollapsedH), 0, 1);
        Expanded.Opacity = _expanded ? Math.Clamp((open - 0.55) / 0.45, 0, 1) : Math.Clamp((open - 0.3) / 0.4, 0, 1) * 0.6;
        Glow.Opacity = open * 0.35;
        EarL.Width = EarL.Height = EarR.Width = EarR.Height = 10 + open * 6;

        bool settled = Math.Abs(_w - _tw) < 0.3 && Math.Abs(_h - _th) < 0.3 && Math.Abs(_vw) + Math.Abs(_vh) < 1;
        if (settled)
        {
            CompositionTarget.Rendering -= OnFrame;
            _animating = false;
            if (!_expanded) Expanded.Visibility = Visibility.Collapsed;
        }
    }

    static void Step(ref double x, ref double v, double target, double k, double c, double dt)
    {
        double a = -k * (x - target) - c * v;
        v += a * dt;
        x += v * dt;
    }

    void OnNotchClick(object sender, MouseButtonEventArgs e)
    {
        if (!_expanded) { Expand(); e.Handled = true; }
    }
    void OnNotchEnter(object sender, MouseEventArgs e) { _hover = true; if (!_expanded) Retarget(); }
    void OnNotchLeave(object sender, MouseEventArgs e) { _hover = false; if (!_expanded) Retarget(); }

    // click anywhere else (another app, the desktop, a transparent part of this layer) -> collapse
    void OnDeactivated(object? sender, EventArgs e) => Collapse();

    void OnPreviewKeyDown(object sender, KeyEventArgs e)
    {
        if (e.Key == Key.Escape) { Collapse(); e.Handled = true; }
    }

    // =========================================================================
    // device connection + events
    // =========================================================================
    void SetConnected(bool ok)
    {
        _connected = ok;
        var brush = ok ? (Brush)FindResource("Cyan") : (Brush)FindResource("Muted");
        Led.Fill = brush;
        MiniDot.Fill = brush;
        StatusText.Text = ok ? "DEVICE CONNECTED" : "DEVICE OFFLINE · CHECK THE USB-C CABLE";
    }

    void OnDeviceEvent(JsonObject e)
    {
        switch (e["type"]?.GetValue<string>())
        {
            case "hello":
                if (e["status"]?["plan"] is JsonObject p && p["status"]?.GetValue<string>() is "pending" or "running") ShowPlan(p);
                break;
            case "plan.proposed":
                ShowPlan((JsonObject)e["plan"]!);
                if (!_expanded) Pulse();
                break;
            case "plan.running":
            case "plan.stopped":
            case "plan.finished":
                if (e["plan"] is JsonObject plan) ShowPlan(plan);
                break;
            case "plan.step":
                if (_plan is not null && e["plan_id"]?.GetValue<string>() == _plan["id"]?.GetValue<string>())
                {
                    int i = e["index"]!.GetValue<int>();
                    if (i < _steps.Count)
                    {
                        _steps[i].Status = e["status"]!.GetValue<string>();
                        foreach (var s in _steps) s.IsActive = s.Index == i && s.Status == "running";
                    }
                }
                break;
            case "voice.listen_request":
                // the device (orb / device chat) wants the PC microphone
                var origin = e["origin"]?.GetValue<string>() ?? "orb";
                if (!_voice.Active) _ = StartVoiceAsync(origin);
                break;
            case "voice.stop_request":
                if (_voice.Active) _ = StopVoiceAsync(send: true);
                break;
            case "voice.partial":
                if (e["origin"]?.GetValue<string>() == "notch") { Input.Text = e["text"]?.GetValue<string>() ?? ""; Input.CaretIndex = Input.Text.Length; }
                break;
        }
    }

    void Pulse()
    {
        var anim = new System.Windows.Media.Animation.DoubleAnimation(0.9, 0, TimeSpan.FromSeconds(1.2)) { AutoReverse = false };
        Glow.BeginAnimation(System.Windows.Media.Effects.DropShadowEffect.OpacityProperty, anim);
    }

    // =========================================================================
    // chat
    // =========================================================================
    void RefreshEmpty() => EmptyState.Visibility = _messages.Count == 0 ? Visibility.Visible : Visibility.Collapsed;

    void OnInputChanged(object sender, TextChangedEventArgs e) =>
        Placeholder.Visibility = Input.Text.Length == 0 ? Visibility.Visible : Visibility.Collapsed;

    void OnInputKeyDown(object sender, KeyEventArgs e)
    {
        if (e.Key == Key.Enter && Keyboard.Modifiers != ModifierKeys.Shift) { e.Handled = true; _ = SendAsync(); }
    }

    void OnSend(object sender, RoutedEventArgs e) => _ = SendAsync();

    void OnNewChat(object sender, RoutedEventArgs e)
    {
        _conv = _history.NewConversation();
        _messages.Clear();
        RefreshEmpty();
        _history.Save();
        Input.Focus();
    }

    async Task SendAsync()
    {
        var text = Input.Text.Trim();
        if (text.Length == 0 || _busy) return;
        _busy = true;
        SendBtn.IsEnabled = false;
        Input.Text = "";
        bool act = ModeAct.IsChecked == true, screen = ScreenToggle.IsChecked == true;
        _settings.IncludeScreen = screen;

        var user = new MessageVm { Role = "user", Text = text, Meta = screen ? "WITH SCREEN" : "" };
        var bot = new MessageVm { Role = "assistant", Text = "…" };
        _messages.Add(user);
        _messages.Add(bot);
        RefreshEmpty();
        Scroller.ScrollToEnd();
        if (_conv.Messages.Count == 0) _conv.Title = text.Length > 40 ? text[..40] : text;
        _conv.Messages.Add(new ChatMessage { Role = "user", Text = text, WithScreen = screen });
        _conv.Updated = DateTimeOffset.Now;
        _history.Save();   // the question is on disk before we even talk to the device

        string raw = "", final = "";
        try
        {
            await foreach (var ev in _device.ChatAsync(text, _conv.DeviceId, act, screen, _cts.Token))
            {
                switch (ev.Type)
                {
                    case "status": bot.Text = ev.Text ?? "…"; break;
                    case "meta":
                        _conv.DeviceId = ev.ConversationId;
                        if (ev.Data["recalled"] is JsonArray rec && rec.Count > 0) bot.Meta = $"RECALLED {rec.Count} FROM HISTORY";
                        break;
                    case "token":
                        raw += ev.Text;
                        bot.Text = raw.Split("```")[0];
                        Scroller.ScrollToEnd();
                        break;
                    case "done":
                        final = ev.Text ?? raw;
                        bot.Text = final;
                        if (ev.Plan is not null) { bot.Meta = $"PLAN · {(ev.Plan["steps"] as JsonArray)?.Count} STEPS"; ShowPlan(ev.Plan); }
                        if (ev.Data["plan_error"]?.GetValue<string>() is { } pe) bot.Meta = "PLAN REJECTED: " + pe;
                        break;
                    case "error":
                        final = "⚠ " + ev.Data["error"];
                        bot.Text = final;
                        break;
                }
            }
        }
        catch (Exception ex) when (ex is HttpRequestException or TaskCanceledException or IOException)
        {
            final = _connected ? "⚠ The device stopped responding. Try again." : "⚠ Can't reach the Violoop device. Is the USB-C cable connected?";
            bot.Text = final;
        }
        finally
        {
            _conv.Messages.Add(new ChatMessage { Role = "assistant", Text = final.Length > 0 ? final : raw });
            _conv.Updated = DateTimeOffset.Now;
            _history.Save();
            _busy = false;
            SendBtn.IsEnabled = true;
            Scroller.ScrollToEnd();
        }
    }

    // =========================================================================
    // plan approval
    // =========================================================================
    void ShowPlan(JsonObject plan)
    {
        _plan = plan;
        var status = plan["status"]?.GetValue<string>() ?? "pending";
        _steps.Clear();
        int current = plan["current"]?.GetValue<int>() ?? -1;
        foreach (var s in StepVm.FromPlan(plan))
        {
            s.IsActive = status == "pending" ? s.Index == 0 : status == "running" && s.Index == current;
            _steps.Add(s);
        }
        PlanTitle.Text = (plan["title"]?.GetValue<string>() ?? "Proposed actions").ToUpperInvariant();
        PlanStatus.Text = status switch
        {
            "pending" => "APPROVAL NEEDED", "running" => "RUNNING ON YOUR PC", "done" => "COMPLETED",
            "stopped" => "STOPPED", "failed" => "FAILED", "rejected" => "REJECTED", _ => status.ToUpperInvariant(),
        } + $" · {_steps.Count} STEPS";
        bool live = status is "pending" or "running";
        PlanApproveBtn.Visibility = status == "pending" ? Visibility.Visible : Visibility.Collapsed;
        PlanStopBtn.Visibility = live ? Visibility.Visible : Visibility.Collapsed;
        PlanCloseBtn.Visibility = live ? Visibility.Collapsed : Visibility.Visible;
        PlanNote.Text = status == "pending" ? "Nothing runs on your PC until you approve." : status == "running" ? "STOP halts it immediately." : "";
        PlanPanel.Visibility = Visibility.Visible;
    }

    async void OnPlanApprove(object sender, RoutedEventArgs e)
    {
        if (_plan?["id"]?.GetValue<string>() is not { } id) return;
        try { if (await _device.ApproveAsync(id) is { } p) ShowPlan(p); }
        catch (HttpRequestException ex) { PlanNote.Text = ex.Message; }
    }

    async void OnPlanStop(object sender, RoutedEventArgs e)
    {
        try { if (await _device.StopAsync() is { } p) ShowPlan(p); }
        catch (HttpRequestException ex) { PlanNote.Text = ex.Message; }
    }

    void OnPlanClose(object sender, RoutedEventArgs e) => PlanPanel.Visibility = Visibility.Collapsed;

    // =========================================================================
    // voice: PC microphone -> device speech-to-text
    // =========================================================================
    async void OnMic(object sender, RoutedEventArgs e)
    {
        if (_voice.Active) await StopVoiceAsync(send: true);
        else await StartVoiceAsync("notch");
    }

    async Task StartVoiceAsync(string origin)
    {
        if (!VoiceCapture.HasMicrophone) { ShowNotice("No microphone found on this PC."); MicBtn.IsChecked = false; return; }
        try
        {
            _voiceOrigin = origin;
            _voiceStream = await _device.OpenVoiceAsync(origin, _cts.Token);
            _voice.Start();
            MicBtn.IsChecked = true;
            Placeholder.Text = "Listening…";
            Retarget();
        }
        catch (Exception ex) when (ex is System.Net.WebSockets.WebSocketException or HttpRequestException or NAudio.MmException)
        {
            MicBtn.IsChecked = false;
            ShowNotice("Voice unavailable: " + ex.Message);
        }
    }

    void OnVoiceChunk(byte[] pcm, double level)
    {
        _ = _voiceStream?.SendPcmAsync(pcm);
        Dispatcher.BeginInvoke(() =>
        {
            var rnd = Random.Shared;
            for (int i = 0; i < MiniWave.Children.Count; i++)
                ((Rectangle)MiniWave.Children[i]).Height = 4 + level * 16 * (0.5 + rnd.NextDouble() * 0.7) * (i is 1 or 3 ? 1.2 : i == 2 ? 1.5 : 0.8);
        });
    }

    async Task StopVoiceAsync(bool send)
    {
        if (!_voice.Active) return;
        _voice.Stop();
        MicBtn.IsChecked = false;
        Placeholder.Text = "Message Violoop…";
        Retarget();
        var vs = _voiceStream;
        _voiceStream = null;
        if (vs is null) return;
        try
        {
            if (!send) { await vs.CancelAsync(); return; }
            var text = await vs.EndAsync(_cts.Token);
            // notch-originated speech becomes a chat message here; orb/device speech is handled on the device
            if (_voiceOrigin == "notch" && text.Length > 0)
            {
                Input.Text = text;
                await SendAsync();
            }
        }
        catch (Exception ex) when (ex is System.Net.WebSockets.WebSocketException or OperationCanceledException) { }
        finally { await vs.DisposeAsync(); }
    }

    // =========================================================================
    // updates (GitHub Releases), shown inside the notch
    // =========================================================================
    bool _updateDismissed;

    async Task CheckUpdatesAsync()
    {
        await _updates.CheckAsync(_cts.Token);
        if (_updates.State == UpdateState.Available) await _updates.DownloadAsync(_cts.Token); // background, verified
    }

    void RenderUpdate()
    {
        var st = _updates.State;
        bool show = !_updateDismissed && st is UpdateState.Available or UpdateState.Downloading or UpdateState.Ready
                    || (st == UpdateState.Error && _updates.Latest is not null);
        UpdateBanner.Visibility = show ? Visibility.Visible : Visibility.Collapsed;
        if (!show) return;
        var v = _updates.Latest?.Version.ToString() ?? "";
        UpdateTitle.Text = $"VIOLOOP {v} IS AVAILABLE";
        UpdateNotes.Text = string.IsNullOrWhiteSpace(_updates.Latest?.Notes) ? "No release notes." : _updates.Latest!.Notes;
        UpdateGoBtn.IsEnabled = st is UpdateState.Ready or UpdateState.Available or UpdateState.Error;
        UpdateGoBtn.Content = st == UpdateState.Ready ? "RESTART & INSTALL" : st == UpdateState.Error ? "RETRY" : "INSTALL";
        UpdateSub.Text = st switch
        {
            UpdateState.Downloading => $"DOWNLOADING… {_updates.Progress}%",
            UpdateState.Ready => "DOWNLOADED AND VERIFIED · YOUR CHATS ARE KEPT",
            UpdateState.Error => "UPDATE FAILED: " + _updates.Error,
            _ => $"YOU HAVE {_updates.Current}",
        };
        if (!_expanded && st == UpdateState.Ready) Pulse();
    }

    void OnUpdateNotes(object sender, RoutedEventArgs e) =>
        UpdateNotesBox.Visibility = UpdateNotesBox.Visibility == Visibility.Visible ? Visibility.Collapsed : Visibility.Visible;

    void OnUpdateLater(object sender, RoutedEventArgs e) { _updateDismissed = true; RenderUpdate(); }

    async void OnUpdateGo(object sender, RoutedEventArgs e)
    {
        if (_updates.State != UpdateState.Ready)
        {
            await _updates.DownloadAsync(_cts.Token);
            return;
        }
        // user confirmed: persist everything, then hand over to the verified new exe
        _history.Save();
        _settings.Save();
        var target = Environment.ProcessPath!;
        try
        {
            SelfUpdate.Launch(_updates.StagedExe!, target);
            ((App)Application.Current).Quit();
        }
        catch (Exception ex) when (ex is System.ComponentModel.Win32Exception or IOException)
        {
            UpdateSub.Text = "COULD NOT START THE INSTALLER: " + ex.Message;
        }
    }

    // =========================================================================
    void ShowNotice(string text)
    {
        _messages.Add(new MessageVm { Role = "assistant", Text = text, Meta = "VIOLOOP" });
        RefreshEmpty();
    }
}
