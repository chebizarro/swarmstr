using Microsoft.UI.Xaml;
using Microsoft.UI.Xaml.Automation;
using Microsoft.UI.Xaml.Automation.Peers;
using Microsoft.UI.Xaml.Controls;

namespace Metiq.App;

// Shared presentation choices for compositions of stock WinUI controls.
internal static class ShellStyle
{
    internal const int PagePadding = 24;
    internal const int SectionSpacing = 12;

    internal static TextBlock Heading(string text, bool page = false)
    {
        var heading = new TextBlock { Text = text, TextWrapping = TextWrapping.Wrap,
            Style = (Style)Application.Current.Resources[page ? "TitleTextBlockStyle" : "SubtitleTextBlockStyle"] };
        AutomationProperties.SetHeadingLevel(heading, page ? AutomationHeadingLevel.Level1 : AutomationHeadingLevel.Level2);
        return heading;
    }

    internal static void Primary(Button button) => button.Style = (Style)Application.Current.Resources["AccentButtonStyle"];

    internal static Expander Section(string title, UIElement content, string? description = null)
    {
        var section = new Expander { Header = title, Content = content,
            HorizontalAlignment = HorizontalAlignment.Stretch, HorizontalContentAlignment = HorizontalAlignment.Stretch };
        AutomationProperties.SetName(section, title);
        if (description is not null)
        {
            section.Header = new StackPanel { Spacing = 4, Children = {
                new TextBlock { Text = title, TextWrapping = TextWrapping.Wrap },
                new TextBlock { Text = description, TextWrapping = TextWrapping.Wrap,
                    Style = (Style)Application.Current.Resources["CaptionTextBlockStyle"] }
            } };
            AutomationProperties.SetHelpText(section, description);
        }
        return section;
    }

    internal static Border Card(UIElement content)
    {
        var card = (Border)Microsoft.UI.Xaml.Markup.XamlReader.Load("""
            <Border xmlns="http://schemas.microsoft.com/winfx/2006/xaml/presentation"
                Background="{ThemeResource CardBackgroundFillColorDefaultBrush}"
                BorderBrush="{ThemeResource CardStrokeColorDefaultBrush}" BorderThickness="1"
                CornerRadius="8" Padding="16"/>
            """);
        card.Child = content;
        return card;
    }

    internal static InfoBar Status() => new() { IsClosable = false, Visibility = Visibility.Collapsed };

    internal static void Show(InfoBar bar, string message, InfoBarSeverity severity = InfoBarSeverity.Informational)
    {
        if (bar.Message == message && bar.Severity == severity) return;
        bar.Severity = severity;
        bar.Message = message;
        bar.Visibility = message.Length == 0 ? Visibility.Collapsed : Visibility.Visible;
        bar.IsOpen = message.Length != 0;
    }
}
