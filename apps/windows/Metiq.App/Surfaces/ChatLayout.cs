using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

internal sealed partial class Shell
{
    private sealed record ChatSession(string Key, string Label);
    private readonly Grid chatLayout = new() { ColumnSpacing = 24, Margin = new Thickness(24, 0, 24, 24), Visibility = Visibility.Collapsed };
    private readonly Grid chatMaster = new() { RowSpacing = 12 };
    private readonly Grid chatDetail = new() { RowSpacing = 8 };
    private readonly ColumnDefinition masterColumn = new();
    private readonly ColumnDefinition detailColumn = new();
    private readonly TextBox sessionSearch = new() { PlaceholderText = "Search sessions" };
    private readonly TextBlock sessionListNote = new() { TextWrapping = TextWrapping.Wrap };
    private readonly TextBlock conversationNote = new() { TextWrapping = TextWrapping.Wrap };
    private readonly TextBlock timelineEmpty = new() { TextWrapping = TextWrapping.Wrap, Visibility = Visibility.Collapsed };
    private readonly Button backToSessions = new() { Content = "Back to sessions" };
    private readonly Button newSession = new() { Content = "New session…" };
    private readonly Button startSession = new() { Content = "Start a conversation…" };
    private readonly TextBlock emptyTitle = ShellStyle.Heading("Select a session");
    private readonly TextBlock emptyExplanation = new() { TextWrapping = TextWrapping.Wrap, TextAlignment = TextAlignment.Center };
    private readonly StackPanel emptyConversation = new() { Spacing = 12, HorizontalAlignment = HorizontalAlignment.Center,
        VerticalAlignment = VerticalAlignment.Center, MaxWidth = 320 };
    private ChatSession[] sessionRows = [], visibleSessions = [];
    private string? chatProfile;
    private bool chatListRequested;

    private FrameworkElement BuildChatLayout()
    {
        chatLayout.ColumnDefinitions.Add(masterColumn);
        chatLayout.ColumnDefinitions.Add(detailColumn);
        chatLayout.Children.Add(chatMaster);
        Grid.SetColumn(chatDetail, 1);
        chatLayout.Children.Add(chatDetail);
        AutomationProperties.SetName(sessionSearch, "Search sessions");
        sessions.DisplayMemberPath = nameof(ChatSession.Label);
        chatMaster.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        chatMaster.RowDefinitions.Add(new RowDefinition { Height = new GridLength(1, GridUnitType.Star) });
        var listHeader = new StackPanel { Spacing = 12,
            Children = { ShellStyle.Heading("Sessions"), newSession, sessionSearch, sessionListNote } };
        chatMaster.Children.Add(listHeader);
        Grid.SetRow(sessions, 1);
        chatMaster.Children.Add(sessions);
        chatDetail.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        chatDetail.RowDefinitions.Add(new RowDefinition { Height = new GridLength(1, GridUnitType.Star) });
        chatDetail.Children.Add(new StackPanel { Spacing = 8, Children = { backToSessions, conversationNote } });
        emptyConversation.Children.Add(new SymbolIcon(Symbol.Message) { HorizontalAlignment = HorizontalAlignment.Center });
        emptyTitle.TextAlignment = TextAlignment.Center;
        emptyConversation.Children.Add(emptyTitle);
        emptyConversation.Children.Add(emptyExplanation);
        startSession.HorizontalAlignment = HorizontalAlignment.Center;
        ShellStyle.Primary(startSession);
        emptyConversation.Children.Add(startSession);
        Grid.SetRow(chatTabs, 1);
        Grid.SetRow(emptyConversation, 1);
        chatDetail.Children.Add(chatTabs);
        chatDetail.Children.Add(emptyConversation);
        chatLayout.SizeChanged += (_, _) => ReflowChat();
        backToSessions.Click += (_, _) =>
        {
            chatListRequested = true;
            updating = true;
            sessions.SelectedItem = null;
            updating = false;
            ReflowChat();
            sessionSearch.Focus(FocusState.Programmatic);
        };
        sessionSearch.TextChanged += (_, _) =>
        {
            if (updating) return;
            updating = true;
            try { ApplySessionFilter(); }
            finally { updating = false; }
        };
        newSession.Click += async (_, _) => await OpenNewSessionAsync();
        startSession.Click += async (_, _) => await OpenNewSessionAsync();
        return chatLayout;
    }

    private async Task OpenNewSessionAsync()
    {
        if (tenancyPage is { } page && navigation.XamlRoot is { } root)
        {
            var error = await page.NewSessionAsync(root, () => !stopping && pairing is not { IsCompleted: false } &&
                pairDialog is null && entryDialog is null && outboxDialog is null);
            if (error is not null && ReferenceEquals(tenancyPage, page) && page.Current)
            {
                presentationError = error;
                Render();
            }
        }
    }

    private void UpdateChatLayout(DaemonContext? context)
    {
        if (chatProfile != context?.Profile.Id)
        {
            chatProfile = context?.Profile.Id;
            sessionSearch.Text = "";
            chatListRequested = false;
        }
        sessionRows = context?.Sessions is { ValueKind: JsonValueKind.Object } snapshot &&
            snapshot.TryObjectProperty("sessions", out var rows) && rows.ValueKind == JsonValueKind.Array
            ? rows.EnumerateArray().Where(row => row.Text("key") is { Length: > 0 })
                .Select(row => new ChatSession(row.Text("key")!, row.Text("displayName") is { Length: > 0 } name ? name : row.Text("key")!))
                .DistinctBy(row => row.Key).ToArray() : [];
        ApplySessionFilter();
        var selected = workspace.Destination.Resource is not null;
        chatTabs.Visibility = selected && context is not null ? Visibility.Visible : Visibility.Collapsed;
        emptyConversation.Visibility = chatTabs.Visibility == Visibility.Visible ? Visibility.Collapsed : Visibility.Visible;
        conversationNote.Text = context?.SessionsSaved == true || workspace.HistorySaved ? "Saved / Offline" : "";
        conversationNote.Visibility = conversationNote.Text.Length > 0 ? Visibility.Visible : Visibility.Collapsed;
        var canCreate = tenancyPage?.CanCreateSession == true;
        newSession.IsEnabled = startSession.IsEnabled = canCreate;
        startSession.Visibility = canCreate ? Visibility.Visible : Visibility.Collapsed;
        emptyTitle.Text = context is null ? "No active daemon" : selected ? "Session unavailable" : "Select a session";
        emptyExplanation.Text = context is null ? "Select or add a daemon in the shell to open Chat." :
            canCreate ? "Open a session from the list, or start a new one." : "Open a session from the list. Session creation is unavailable for this connection.";
        ReflowChat();
    }

    private void ApplySessionFilter()
    {
        var query = sessionSearch.Text.Trim();
        var matches = sessionRows.Where(row => row.Label.Contains(query, StringComparison.OrdinalIgnoreCase) ||
            row.Key.Contains(query, StringComparison.OrdinalIgnoreCase)).ToArray();
        if (!visibleSessions.SequenceEqual(matches))
        {
            visibleSessions = matches;
            sessions.ItemsSource = visibleSessions;
        }
        sessions.SelectedItem = chatListRequested ? null : visibleSessions.FirstOrDefault(row => row.Key == workspace.Destination.Resource);
        sessionListNote.Text = matches.Length != 0 ? "" : query.Length != 0 ? "No matching sessions." : "No sessions to show.";
        sessionListNote.Visibility = sessionListNote.Text.Length == 0 ? Visibility.Collapsed : Visibility.Visible;
    }

    private void ReflowChat()
    {
        var split = chatLayout.ActualWidth >= 480;
        var showDetail = split || !chatListRequested && workspace.Destination.Resource is not null;
        var showList = split || !showDetail;
        masterColumn.Width = split ? new GridLength(176) : showList ? new GridLength(1, GridUnitType.Star) : new GridLength(0);
        detailColumn.Width = split || showDetail ? new GridLength(1, GridUnitType.Star) : new GridLength(0);
        chatLayout.ColumnSpacing = split ? 24 : 0;
        chatMaster.Visibility = showList ? Visibility.Visible : Visibility.Collapsed;
        chatDetail.Visibility = showDetail ? Visibility.Visible : Visibility.Collapsed;
        backToSessions.Visibility = !split && showDetail ? Visibility.Visible : Visibility.Collapsed;
    }
}
