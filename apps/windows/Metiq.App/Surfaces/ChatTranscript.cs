using System.Text.Json;
using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;
using Microsoft.UI.Xaml.Input;
using Microsoft.UI.Xaml.Markup;
using Windows.System;

namespace Metiq.App;

internal sealed partial class Shell
{
    private sealed record TimelineRow(string? EntryID, bool FromUser, string Caption, string Text);

    private readonly StackPanel responseInProgress = new() { Orientation = Orientation.Horizontal, Spacing = 8,
        Margin = new Thickness(12, 0, 0, 0), Visibility = Visibility.Collapsed };
    private readonly ProgressRing responseSpinner = new() { Width = 16, Height = 16, IsActive = false };

    private sealed class TimelineTemplates : DataTemplateSelector
    {
        private readonly DataTemplate outgoing = Bubble(outgoing: true);
        private readonly DataTemplate incoming = Bubble(outgoing: false);
        protected override DataTemplate SelectTemplateCore(object item) => item is TimelineRow { FromUser: true } ? outgoing : incoming;
        protected override DataTemplate SelectTemplateCore(object item, DependencyObject container) => SelectTemplateCore(item);

        private static DataTemplate Bubble(bool outgoing)
        {
            var alignment = outgoing ? "Right" : "Left";
            var margin = outgoing ? "32,0,0,8" : "0,0,32,8";
            var tint = outgoing ? "<Border CornerRadius=\"8\" Background=\"{ThemeResource AccentFillColorDefaultBrush}\" Opacity=\"0.14\" IsHitTestVisible=\"False\"/>" : "";
            return (DataTemplate)XamlReader.Load($$"""
                <DataTemplate xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation">
                    <Border HorizontalAlignment="{{alignment}}" MaxWidth="540" Margin="{{margin}}" CornerRadius="8"
                            Background="{ThemeResource CardBackgroundFillColorDefaultBrush}"
                            BorderBrush="{ThemeResource CardStrokeColorDefaultBrush}" BorderThickness="1">
                        <Grid>
                            {{tint}}
                            <StackPanel Padding="12,8" Spacing="4">
                                <TextBlock Text="{Binding Caption}" Style="{ThemeResource CaptionTextBlockStyle}"
                                    Foreground="{ThemeResource TextFillColorSecondaryBrush}" TextWrapping="Wrap"/>
                                <TextBlock Text="{Binding Text}" TextWrapping="Wrap" IsTextSelectionEnabled="True"/>
                            </StackPanel>
                        </Grid>
                    </Border>
                </DataTemplate>
                """);
        }
    }

    private static TimelineRow? TimelineEntry(JsonElement row)
    {
        var role = row.Text("role");
        var value = role == "tool" && row.TryObjectProperty("meta", out var meta) ? meta.Text("tool_call_id") :
            role == "tool" ? null : row.Text("text");
        if (value is not { Length: > 0 } text) return null;
        var title = role switch { "assistant" => "Assistant", "user" => "You", "tool" => "Tool result", _ => "Message" };
        if (row.TryObjectProperty("unix", out var timestamp) && timestamp.ValueKind == JsonValueKind.Number &&
            timestamp.TryGetInt64(out long seconds) && seconds is > 0 and <= 253402300799)
            title += $" · {DateTimeOffset.FromUnixTimeSeconds(seconds).ToLocalTime():g}";
        return new(row.Text("entry_id"), role == "user", title, text);
    }

    private void WireTranscript()
    {
        transcript.ItemTemplateSelector = new TimelineTemplates();
        transcript.ItemContainerStyle = (Style)XamlReader.Load("""
            <Style xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation" TargetType="ListViewItem">
                <Setter Property="HorizontalContentAlignment" Value="Stretch"/>
                <Setter Property="Padding" Value="0"/>
            </Style>
            """);
        var provisional = new TextBlock { Text = "Assistant is responding…", TextWrapping = TextWrapping.Wrap,
            Style = (Style)Application.Current.Resources["CaptionTextBlockStyle"] };
        AutomationProperties.SetLiveSetting(provisional, AutomationLiveSetting.Polite);
        responseInProgress.Children.Add(responseSpinner);
        responseInProgress.Children.Add(provisional);
    }

    private void WireComposer()
    {
        composer.ColumnDefinitions.Add(new ColumnDefinition { Width = new GridLength(1, GridUnitType.Star) });
        composer.ColumnDefinitions.Add(new ColumnDefinition { Width = GridLength.Auto });
        composer.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        composer.RowDefinitions.Add(new RowDefinition { Height = GridLength.Auto });
        composer.Children.Add(draft);
        ShellStyle.Primary(send);
        send.VerticalAlignment = VerticalAlignment.Bottom;
        ToolTipService.SetToolTip(send, "Send (Ctrl+Enter)");
        AutomationProperties.SetAcceleratorKey(send, "Ctrl+Enter");
        Grid.SetColumn(send, 1);
        composer.Children.Add(send);
        foreach (var action in new[] { steer, attach, chatControls }) composeCommands.SecondaryCommands.Add(action);
        AutomationProperties.SetName(composeCommands, "Message actions");
        composeCommands.HorizontalAlignment = HorizontalAlignment.Right;
        Grid.SetRow(composeCommands, 1);
        Grid.SetColumn(composeCommands, 1);
        composer.Children.Add(composeCommands);
        var sendShortcut = new KeyboardAccelerator { Key = VirtualKey.Enter, Modifiers = VirtualKeyModifiers.Control, ScopeOwner = draft };
        sendShortcut.Invoked += async (_, args) => { args.Handled = true; await SendDraftAsync(); };
        draft.KeyboardAccelerators.Add(sendShortcut);
        send.Click += async (_, _) => await SendDraftAsync();
    }
}
