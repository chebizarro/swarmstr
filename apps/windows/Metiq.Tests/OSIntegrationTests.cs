using Xunit;

namespace Metiq;

public sealed class OSIntegrationTests
{
    [Fact]
    public void ApprovalNotificationCannotDecide()
    {
        var route = DesktopNotificationRoute.Create(Guid.NewGuid().ToString("D"))!;
        Assert.Equal("inbox", route.Section);
        Assert.Equal(2, route.Arguments().Count);
        Assert.Equal(route, DesktopNotificationRoute.Parse(route.Arguments()));
        foreach (var key in new[] { "decision", "approvalId", "command", "session", "token" })
        {
            var fields = route.Arguments();
            fields.Add(key, "allow");
            Assert.Null(DesktopNotificationRoute.Parse(fields));
        }
        Assert.Null(route.Destination(null));
    }
}
