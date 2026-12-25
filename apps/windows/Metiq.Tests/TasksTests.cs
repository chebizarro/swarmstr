using Metiq;
using Xunit;

public class TasksTests
{
    [Fact]
    public void TaskReorderDoesNotDispatch()
    {
        var order = new TaskVisualOrder();
        string[] daemonOrder = ["a", "b", "c"];
        order.Reconcile(daemonOrder);
        order.Move("b", -1);
        order.Reconcile(["a", "b", "d"]);
        Assert.Equal(new[] { "b", "a", "d" }, order.Ids);
        Assert.Equal(new[] { "a", "b", "c" }, daemonOrder);
    }
}
