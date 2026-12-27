# Run in the target Metiq user's interactive Windows desktop after pairing.
# Audits the realized, visible Control View; it does not certify unvisited
# dialogs, offscreen virtualized rows, or dynamically enabled controls.
param(
    [Parameter(Mandatory=$true)][int]$AppProcessId,
    [string[]]$Routes = @('Overview','Chat','Tasks','Routines','Library','Capabilities','Connections','Settings','Diagnostics','Workspace')
)
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes
Add-Type -ReferencedAssemblies UIAutomationClient, UIAutomationTypes, WindowsBase -TypeDefinition @'
using System;
using System.Diagnostics;
using System.Threading;
using System.Windows.Automation;

public sealed class MetiqPageMount : IDisposable {
    readonly AutomationElement root;
    readonly AutoResetEvent changed = new AutoResetEvent(false);
    public MetiqPageMount(AutomationElement root) {
        this.root = root;
        Automation.AddStructureChangedEventHandler(root, TreeScope.Subtree, OnChanged);
        Automation.AddAutomationPropertyChangedEventHandler(root, TreeScope.Subtree, OnProperty,
            AutomationElement.NameProperty, AutomationElement.IsOffscreenProperty, SelectionItemPattern.IsSelectedProperty);
    }
    void OnChanged(object sender, StructureChangedEventArgs args) { changed.Set(); }
    void OnProperty(object sender, AutomationPropertyChangedEventArgs args) { changed.Set(); }
    public AutomationElement Wait(Condition condition, int timeoutMs, bool checkContent) {
        var timer = Stopwatch.StartNew();
        do {
            try {
                var page = root.FindFirst(TreeScope.Descendants, condition);
                if (page != null && (!checkContent || page.Current.IsKeyboardFocusable ||
                    page.FindFirst(TreeScope.Descendants, Automation.ControlViewCondition) != null)) return page;
            } catch (ElementNotAvailableException) { /* Await the next tree event. */ }
        } while (changed.WaitOne(Math.Max(0, timeoutMs - (int)timer.ElapsedMilliseconds)) && timer.ElapsedMilliseconds < timeoutMs);
        return null;
    }
    public void Dispose() {
        Automation.RemoveStructureChangedEventHandler(root, OnChanged);
        Automation.RemoveAutomationPropertyChangedEventHandler(root, OnProperty);
        changed.Dispose();
    }
}
'@
$element = [Windows.Automation.AutomationElement]
$scope = [Windows.Automation.TreeScope]
$process = Get-Process -Id $AppProcessId
if ($process.SessionId -ne [Diagnostics.Process]::GetCurrentProcess().SessionId -or !$process.MainWindowHandle) {
    throw 'The specified process has no app window in this interactive session.'
}
$root = $element::FromHandle($process.MainWindowHandle)
function Condition($property, $value) { New-Object Windows.Automation.PropertyCondition($property, $value) }
$focusable = New-Object Windows.Automation.AndCondition((Condition $element::IsKeyboardFocusableProperty $true),
    (Condition $element::IsEnabledProperty $true), (Condition $element::IsOffscreenProperty $false),
    [Windows.Automation.Automation]::ControlViewCondition)
$unnamed = 0
$mount = New-Object MetiqPageMount($root)
try { foreach ($route in $Routes) {
    $routeSelector = New-Object Windows.Automation.AndCondition((Condition $element::NameProperty $route),
        (Condition $element::ControlTypeProperty ([Windows.Automation.ControlType]::ListItem)))
    $item = $mount.Wait($routeSelector, 10000, $false)
    if (!$item) { throw "Native route not found: $route" }
    $selection = $item.GetCurrentPattern([Windows.Automation.SelectionItemPattern]::Pattern)
    $selection.Select()
    if (!$selection.Current.IsSelected) { throw "Native route did not become selected: $route" }
    $pageNames = switch ($route) {
        'Library' { @('Library views','Library content'); break }
        'Chat' { @('Chat views','Search sessions'); break }
        default { @("$route content") }
    }
    [Windows.Automation.Condition[]]$conditions = @($pageNames | ForEach-Object { Condition $element::NameProperty $_ })
    $pageName = if ($conditions.Count -eq 1) { $conditions[0] } else { New-Object Windows.Automation.OrCondition -ArgumentList (, $conditions) }
    $ready = New-Object Windows.Automation.AndCondition($pageName, (Condition $element::IsOffscreenProperty $false))
    $page = $mount.Wait($ready, 10000, $true)
    if (!$page) { throw "No visible mounted content for $route" }
    # Audit the mounted window, including shell commands and any sibling
    # panes. Shell controls cannot satisfy the separate page-mount check.
    $controls = $root.FindAll($scope::Descendants, $focusable)
    if (!$controls.Count) { throw "No visible focusable controls on the mounted $route page" }
    foreach ($control in $controls) {
        $state = $control.Current
        if (![string]::IsNullOrWhiteSpace($state.Name)) { continue }
        $unnamed++
        $parent = [Windows.Automation.TreeWalker]::ControlViewWalker.GetParent($control)
        $parentName = if ($parent) { $parent.Current.Name } else { '' }
        "UNNAMED route=$route type=$($state.ControlType.ProgrammaticName) class=$($state.ClassName) id=$($state.AutomationId) parent=$parentName bounds=$($state.BoundingRectangle)"
    }
    "ROUTE_AUDITED $route content=[$($page.Current.Name)] focusable=$($controls.Count)"
} } finally { $mount.Dispose() }
if ($unnamed) { throw "$unnamed focusable controls had no accessible name." }
'FOCUSABLE_NAMES_PASSED'
