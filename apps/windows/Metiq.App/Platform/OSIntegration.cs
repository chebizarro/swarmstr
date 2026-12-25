using System.Runtime.InteropServices;
using System.Security;
using System.Text.Json;
using Microsoft.UI.Dispatching;
using Metiq.App.Gateway;
using Microsoft.Windows.AppLifecycle;
using Microsoft.Windows.AppNotifications;
using Microsoft.Windows.AppNotifications.Builder;
using Microsoft.Win32;

namespace Metiq.App;

// Only the application shell owns the tray HWND. The callbacks below never
// receive RPC methods, approval choices or credentials.
internal sealed class OSIntegration : IDisposable
{
    private readonly DispatcherQueue queue;
    private readonly Action<DesktopNotificationRoute> navigate;
    private AppNotificationManager? notifications;
    private readonly Dictionary<DaemonContext, (long Generation, HashSet<string> Ids)> approvalRows = [];
    private readonly Action restore;
    private readonly Func<IReadOnlyList<(string Text, Action Action)>> menu;
    private readonly TrayProcedure procedure;
    private readonly nint hwnd;
    private readonly uint taskbarCreated;
    private readonly bool trayEnabled, subclassInstalled;
    private readonly Action? quickEntry, talkToggle;
    private bool hotkeyRegistered, talkRegistered;
    private readonly bool sessionRegistered;
    private readonly Action<bool>? sessionLock;
    private bool listening, lastActive;
    private string lastStatus = "disconnected";
    private int lastPending;
    private const int TalkId = 0x4d55;
    private const int QuickEntryId = 0x4d54;
    internal string HotkeyStatus { get; private set; } = QuickEntryHotkey.Off;
    private Action? readyProbe;
    private bool disposed;
    private NotificationIcon icon;
    internal bool HasTray { get; private set; }

    private const uint Callback = 0x8000 + 83;
    private const string RunKey = @"Software\Microsoft\Windows\CurrentVersion\Run";
    private const string RunValue = "MetiqDesktop";

    internal OSIntegration(DispatcherQueue queue, nint hwnd, Action restore, Action<DesktopNotificationRoute> navigate,
        Func<IReadOnlyList<(string Text, Action Action)>> menu, bool enableNotifications = true, Action? quickEntry = null, Action? talkToggle = null, Action<bool>? sessionLock = null)
    {
        this.queue = queue;
        this.hwnd = hwnd;
        this.restore = restore;
        this.navigate = navigate;
        this.menu = menu;
        this.quickEntry = quickEntry;
        this.talkToggle = talkToggle;
        this.sessionLock = sessionLock;
        procedure = OnMessage;
        taskbarCreated = RegisterWindowMessage("TaskbarCreated");
        icon = new() { Size = (uint)Marshal.SizeOf<NotificationIcon>(), Window = hwnd, Id = 1, Flags = 0x87,
            Callback = Callback, Tip = "", Info = "", Title = "" };
        SetIcon("disconnected", 0);
        bool trayAllowed = taskbarCreated != 0 && DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_status_item);
        subclassInstalled = (trayAllowed || quickEntry is not null || talkToggle is not null || sessionLock is not null) && SetWindowSubclass(hwnd, procedure, 1, 0);
        sessionRegistered = subclassInstalled && sessionLock is not null && WTSRegisterSessionNotification(hwnd, 0);
        if (sessionRegistered) sessionLock?.Invoke(!ActiveUnlockedSession());
        trayEnabled = trayAllowed && subclassInstalled;
        if (trayEnabled) RegisterTray();
        if (enableNotifications && DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_notification_routing))
            RegisterNotifications();
    }

    internal string ConfigureHotkey(int digit)
    {
        if (hotkeyRegistered) UnregisterHotKey(hwnd, QuickEntryId);
        hotkeyRegistered = false;
        return HotkeyStatus = QuickEntryHotkey.Register(digit, key =>
            hotkeyRegistered = subclassInstalled && quickEntry is not null &&
                DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_quick_entry) &&
                RegisterHotKey(hwnd, QuickEntryId, 0x4007, key)); // no repeat + Alt + Ctrl + Shift
    }

    internal string TalkStatus { get; private set; } = TalkHotkey.Off;

    internal string ConfigureTalkHotkey(int digit)
    {
        if (talkRegistered) UnregisterHotKey(hwnd, TalkId);
        talkRegistered = false;
        return TalkStatus = TalkHotkey.Register(digit, key =>
            talkRegistered = subclassInstalled && talkToggle is not null &&
                RegisterHotKey(hwnd, TalkId, 0x4003, key)); // no repeat + Alt + Ctrl
    }

    private void RegisterTray()
    {
        HasTray = Shell_NotifyIcon(0, ref icon);
        if (HasTray)
        {
            icon.Version = 4;
            if (!Shell_NotifyIcon(4, ref icon))
            {
                Shell_NotifyIcon(2, ref icon);
                HasTray = false;
            }
        }
    }

    internal event Action TrayRecreated { add => readyProbe += value; remove => readyProbe -= value; }

    private nint OnMessage(nint window, uint message, nuint wparam, nint lparam, nuint subclass, nuint reference)
    {
        if (!disposed && sessionRegistered && message == 0x02B1) // WM_WTSSESSION_CHANGE
        {
            switch (wparam)
            {
                case 2: case 4: case 6: case 7: // console/remote disconnect, logoff, lock
                    sessionLock?.Invoke(true);
                    break;
                case 1: case 3: case 5: case 8: // connect, logon, unlock
                    sessionLock?.Invoke(!ActiveUnlockedSession());
                    break;
            }
        }
        if (message == 0x0312 && wparam == TalkId && talkRegistered)
        {
            queue.TryEnqueue(() => { if (!disposed && talkRegistered) talkToggle?.Invoke(); });
            return 0;
        }
        if (message == 0x0312 && wparam == QuickEntryId && hotkeyRegistered)
        {
            queue.TryEnqueue(() => { if (!disposed && hotkeyRegistered) quickEntry?.Invoke(); });
            return 0;
        }
        if (trayEnabled && message == taskbarCreated)
        {
            RegisterTray();
            if (!HasTray) queue.TryEnqueue(() => { if (!disposed) restore(); });
            else readyProbe?.Invoke();
        }
        else if (trayEnabled && message == Callback)
        {
            switch ((uint)(long)lparam & 0xffff)
            {
                case 0x202: // WM_LBUTTONUP
                case 0x400: // NIN_SELECT
                case 0x401: // NIN_KEYSELECT
                    queue.TryEnqueue(() => { if (!disposed) restore(); });
                    return 0;
                case 0x7b: // WM_CONTEXTMENU (NOTIFYICON_VERSION_4)
                    int coords = unchecked((int)wparam);
                    queue.TryEnqueue(() => { if (!disposed) ShowMenu((short)coords, (short)(coords >> 16)); });
                    return 0;
            }
        }
        return DefSubclassProc(window, message, wparam, lparam);
    }

    private void ShowMenu(int x, int y)
    {
        var items = menu();
        nint popup = CreatePopupMenu();
        if (popup == 0) return;
        uint selected;
        try
        {
            for (int i = 0; i < items.Count; ++i)
                AppendMenu(popup, 0, (nuint)(i + 1), items[i].Text);
            if (x == -1 && y == -1 && GetCursorPos(out var cursor)) (x, y) = (cursor.X, cursor.Y);
            SetForegroundWindow(hwnd);
            selected = TrackPopupMenu(popup, 0x102, x, y, 0, hwnd, 0);
            PostMessage(hwnd, 0, 0, 0);
        }
        finally { DestroyMenu(popup); }
        if (selected > 0 && selected <= (uint)items.Count) items[(int)selected - 1].Action();
        else if (HasTray) Shell_NotifyIcon(3, ref icon); // NIM_SETFOCUS
    }

    internal void SetListening(bool value)
    {
        listening = value;
        SetIcon(lastStatus, lastPending, lastActive);
    }

    private void SetIcon(string status, int pending, bool active = false)
    {
        (lastStatus, lastPending, lastActive) = (status, pending, active);
        var (symbol, label) = status switch
        {
            "connecting" or "loading" or "offline — reconnecting" => (32518, "Connecting"),
            "ready" when pending > 0 => (32515, "Attention"), // IDI_WARNING
            "ready" when active => (32516, "Active"), // IDI_INFORMATION
            "ready" => (32512, "Ready"), // IDI_APPLICATION
            "disconnected" => (32514, "Disconnected"), // IDI_QUESTION
            "stopped" => (32514, "Disconnected"),
            _ => (32515, "Attention")
        };
        string tip = listening ? "Metiq: Listening for Hey Metiq" : $"Metiq: {label} · {pending} pending";
        if (listening) symbol = 32516;
        if (tip == icon.Tip) return;
        icon.Tip = tip;
        icon.Icon = LoadIcon(0, symbol);
        if (HasTray) Shell_NotifyIcon(1, ref icon);
    }

    internal void Observe(DaemonContext? context, bool foreground)
    {
        if (context is null) { SetIcon("disconnected", 0); return; }
        bool readable = context.AllowsDesktopRead(DesktopContract.Feature.Feature_approvals_read);
        var rows = readable && context.Approvals.ValueKind == JsonValueKind.Array ? context.Approvals : default;
        var ids = rows.ValueKind == JsonValueKind.Array
            ? rows.EnumerateArray().Select(row => row.Text("id")).OfType<string>().ToHashSet(StringComparer.Ordinal) : null;
        SetIcon(context.Status, ids?.Count ?? 0, context.HasActiveRuns);
        if (ids is null) { approvalRows.Remove(context); return; }
        if (approvalRows.TryGetValue(context, out var previous) && previous.Generation == context.Generation &&
            !foreground && ids.Except(previous.Ids).Any() && DesktopNotificationRoute.Create(context.Profile.Id) is { } route)
            Notify(route);
        approvalRows[context] = (context.Generation, ids);
    }

    private void RegisterNotifications()
    {
        try
        {
            notifications = AppNotificationManager.Default;
            notifications.NotificationInvoked += Invoked;
            notifications.Register();
            var activation = AppInstance.GetCurrent().GetActivatedEventArgs();
            if (activation.Kind == ExtendedActivationKind.AppNotification &&
                activation.Data is AppNotificationActivatedEventArgs args) Invoked(notifications, args);
        }
        catch (Exception e) when (e is COMException or InvalidOperationException or UnauthorizedAccessException)
        {
            if (notifications is not null) notifications.NotificationInvoked -= Invoked;
            notifications = null;
        }
    }

    private void Invoked(AppNotificationManager sender, AppNotificationActivatedEventArgs args)
    {
        if (DesktopNotificationRoute.Parse(new Dictionary<string, string>(args.Arguments, StringComparer.Ordinal)) is { } route)
            queue.TryEnqueue(() => { if (!disposed) navigate(route); });
    }

    internal void Notify(DesktopNotificationRoute route)
    {
        if (notifications is null) return;
        bool inbox = route.Section == "inbox";
        try
        {
            var builder = new AppNotificationBuilder().AddText(inbox ? "Approval Requested" : "Session Updated")
                .AddText(inbox ? "Open Metiq to review the request." : "Open Metiq to view the session.");
            var button = new AppNotificationButton(inbox ? "Review Request" : "Open Session");
            foreach (var (key, value) in route.Arguments())
            {
                builder.AddArgument(key, value);
                button.AddArgument(key, value);
            }
            var toast = builder.AddButton(button).BuildNotification();
            toast.Group = route.Profile;
            toast.Tag = route.Section;
            notifications.Show(toast);
        }
        catch (Exception e) when (e is COMException or InvalidOperationException or UnauthorizedAccessException) { }
    }

    private static string? LoginCommand => Environment.ProcessPath is { } path ? $"\"{path}\" --background" : null;
    internal static bool LoginEnabled()
    {
        try
        {
            using var key = Registry.CurrentUser.OpenSubKey(RunKey);
            return LoginCommand is { } command && string.Equals(key?.GetValue(RunValue) as string, command, StringComparison.OrdinalIgnoreCase);
        }
        catch (Exception e) when (e is IOException or UnauthorizedAccessException or SecurityException) { return false; }
    }

    internal static void SetLogin(bool enabled)
    {
        if (!DesktopNotificationRoute.Local(DesktopContract.Feature.Feature_app_autostart) || LoginCommand is not { } command)
            throw new InvalidOperationException("App autostart unavailable.");
        using var key = Registry.CurrentUser.CreateSubKey(RunKey);
        if (enabled) key.SetValue(RunValue, command, RegistryValueKind.String);
        else key.DeleteValue(RunValue, false);
    }

    public void Dispose()
    {
        if (disposed) return;
        disposed = true;
        if (hotkeyRegistered) UnregisterHotKey(hwnd, QuickEntryId);
        if (talkRegistered) UnregisterHotKey(hwnd, TalkId);
        if (HasTray) Shell_NotifyIcon(2, ref icon);
        if (sessionRegistered) WTSUnRegisterSessionNotification(hwnd);
        if (subclassInstalled) RemoveWindowSubclass(hwnd, procedure, 1);
        HasTray = false;
        if (notifications is not null)
        {
            notifications.NotificationInvoked -= Invoked;
            try { notifications.Unregister(); }
            catch (COMException) { }
        }
    }

    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    private struct NotificationIcon
    {
        internal uint Size;
        internal nint Window;
        internal uint Id, Flags, Callback;
        internal nint Icon;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 128)] internal string Tip;
        internal uint State, Mask;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 256)] internal string Info;
        internal uint Version;
        [MarshalAs(UnmanagedType.ByValTStr, SizeConst = 64)] internal string Title;
        internal uint InfoFlags;
        internal Guid Guid;
        internal nint Balloon;
    }

    [StructLayout(LayoutKind.Sequential)] private struct Point { internal int X, Y; }
    [UnmanagedFunctionPointer(CallingConvention.Winapi)]
    private delegate nint TrayProcedure(nint hwnd, uint msg, nuint w, nint l, nuint id, nuint data);
    [DllImport("user32")] [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool RegisterHotKey(nint hwnd, int id, uint modifiers, uint key);
    [DllImport("user32")] [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool UnregisterHotKey(nint hwnd, int id);
    private static bool ActiveUnlockedSession()
    {
        const int WTSSessionInfoEx = 25;
        if (!WTSQuerySessionInformation(0, -1, WTSSessionInfoEx, out nint buffer, out uint size)) return false;
        try
        {
            // WTSINFOEXW: 4-byte level, padding for 8-byte aligned data union,
            // then DWORD SessionId, WTS_CONNECTSTATE_CLASS, LONG SessionFlags.
            return size >= 20 && Marshal.ReadInt32(buffer, 0) == 1 &&
                   Marshal.ReadInt32(buffer, 12) == 0 && Marshal.ReadInt32(buffer, 16) == 1;
        }
        finally { WTSFreeMemory(buffer); }
    }

    [DllImport("wtsapi32.dll")]
    private static extern bool WTSRegisterSessionNotification(nint window, uint flags);
    [DllImport("wtsapi32.dll")]
    private static extern bool WTSUnRegisterSessionNotification(nint window);
    [DllImport("wtsapi32.dll", CharSet = CharSet.Unicode)]
    private static extern bool WTSQuerySessionInformation(nint server, int session, int kind, out nint buffer, out uint size);
    [DllImport("wtsapi32.dll")]
    private static extern void WTSFreeMemory(nint buffer);

    [DllImport("comctl32")] [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool SetWindowSubclass(nint hwnd, TrayProcedure proc, nuint id, nuint data);
    [DllImport("comctl32")] [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool RemoveWindowSubclass(nint hwnd, TrayProcedure proc, nuint id);
    [DllImport("comctl32")] private static extern nint DefSubclassProc(nint hwnd, uint msg, nuint w, nint l);
    [DllImport("shell32", EntryPoint = "Shell_NotifyIconW")] [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool Shell_NotifyIcon(uint message, ref NotificationIcon data);
    [DllImport("user32", EntryPoint = "RegisterWindowMessageW", CharSet = CharSet.Unicode)]
    private static extern uint RegisterWindowMessage(string text);
    [DllImport("user32", EntryPoint = "LoadIconW")] private static extern nint LoadIcon(nint instance, nint name);
    [DllImport("user32")] private static extern nint CreatePopupMenu();
    [DllImport("user32", EntryPoint = "AppendMenuW", CharSet = CharSet.Unicode)]
    private static extern bool AppendMenu(nint menu, uint flags, nuint id, string text);
    [DllImport("user32")] private static extern uint TrackPopupMenu(nint menu, uint flags, int x, int y, int reserved, nint hwnd, nint rect);
    [DllImport("user32")] private static extern bool DestroyMenu(nint menu);
    [DllImport("user32")] private static extern bool GetCursorPos(out Point point);
    [DllImport("user32")] private static extern bool SetForegroundWindow(nint hwnd);
    [DllImport("user32", EntryPoint = "PostMessageW")] private static extern bool PostMessage(nint hwnd, uint msg, nuint w, nint l);
}
