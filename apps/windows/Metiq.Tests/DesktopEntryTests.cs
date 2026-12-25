using Xunit;

namespace Metiq;

public sealed class DesktopEntryTests
{
    [Fact]
    public void SharedDeepLinkVectors()
    {
        foreach (var line in File.ReadLines(Path.Combine(AppContext.BaseDirectory, "vectors", "desktop-link-vectors.tsv")))
        {
            if (line.StartsWith('#')) continue;
            var fields = line.Split('\t');
            var link = DesktopLink.Parse(fields[1]);
            var actual = link is null ? "reject" : link.Target.Section.ToString().ToLowerInvariant() +
                (link.Target.Resource is { } key ? ":" + key : "");
            Assert.Equal(fields[0], actual);
        }
    }

    [Fact]
    public void LinkWaitsForProfilesAndCurrentGrant()
    {
        var link = DesktopLink.Parse("metiq://open?profile=12345678-abcd-4111-8111-123456789abc&section=chat&session=one")!;
        var wait = DesktopLink.Resolution.Waiting;
        var inert = DesktopLink.Resolution.Unavailable;
        Assert.Equal(wait, link.Resolve(false, false, false, false, false, false, false));
        Assert.Equal(inert, link.Resolve(true, false, false, false, false, false, false));
        Assert.Equal(wait, link.Resolve(true, true, true, false, false, false, false));
        Assert.Equal(inert, link.Resolve(true, true, false, false, true, true, true));
        Assert.Equal(wait, link.Resolve(true, true, false, true, false, true, false));
        Assert.Equal(inert, link.Resolve(true, true, false, true, true, true, false));
        Assert.Equal(DesktopLink.Resolution.Navigate, link.Resolve(true, true, false, true, true, true, true));
    }

    [Fact]
    public void ConflictLeavesInAppShortcutAndMenu()
    {
        int attempts = 0;
        Assert.Equal(QuickEntryHotkey.Off, QuickEntryHotkey.Register(0, _ => { attempts++; return false; }));
        Assert.Equal(0, attempts);
        var conflict = QuickEntryHotkey.Register(2, key => { Assert.Equal((uint)'2', key); attempts++; return false; });
        Assert.Equal(1, attempts);
        Assert.Contains("menu", conflict);
        Assert.Contains("Ctrl+Shift+J", conflict);
    }
}
