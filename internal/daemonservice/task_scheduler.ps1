$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding($false)
$r = ConvertFrom-Json ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String([Console]::In.ReadToEnd())))
function Resolve-Sid($name) {
    if ($name -match '^S-1-\d+(-\d+)+$') { return $name }
    return ([Security.Principal.NTAccount]$name).Translate([Security.Principal.SecurityIdentifier]).Value
}
try {
    $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
    $s = New-Object -ComObject 'Schedule.Service'
    $s.Connect()
    $folder = $s.GetFolder('\')
    $task = $null
    try { $task = $folder.GetTask($r.Name) }
    catch {
        if ($_.Exception.InnerException.HResult -ne -2147024894 -and $_.Exception.HResult -ne -2147024894) { throw }
    }
    if ($r.Op -eq 'create') {
        if ($null -ne $task) { throw 'exists' }
        $d = $s.NewTask(0)
        $d.RegistrationInfo.Description = $r.Marker
        $d.Principal.UserId = $sid
        $d.Principal.LogonType = 3 # InteractiveToken, never a password or S4U task
        $d.Principal.RunLevel = 0 # LeastPrivilege even from an elevated CLI
        $d.Settings.ExecutionTimeLimit = 'PT0S'
        $d.Settings.DisallowStartIfOnBatteries = $false
        $d.Settings.StopIfGoingOnBatteries = $false
        $d.Settings.AllowHardTerminate = $false
        $d.Settings.MultipleInstances = 2 # IgnoreNew
        $action = $d.Actions.Create(0) # Exec, no shell
        $action.Path = $r.Binary
        $action.Arguments = $r.Arguments
        $action.WorkingDirectory = $r.Directory
        if ($r.Autostart) { $d.Triggers.Create(9).UserId = $sid }
        $null = $folder.RegisterTaskDefinition($r.Name, $d, 2, $sid, $null, 3, $null) # Create only
    } elseif ($r.Op -eq 'inspect') {
        if ($null -eq $task) { '{}'; exit 0 }
        $d = $task.Definition
        $action = $null
        $triggerOK = $d.Triggers.Count -eq 0
        if ($d.Triggers.Count -eq 1) {
            $t = $d.Triggers.Item(1)
            if ($t.Type -eq 9) {
                $triggerOK = $t.Enabled -and (Resolve-Sid $t.UserId) -eq $sid -and
                    !$t.StartBoundary -and !$t.EndBoundary -and (!$t.Delay -or $t.Delay -eq 'PT0S') -and
                    !$t.Repetition.Interval -and !$t.Repetition.Duration
            }
        }
        if ($d.Actions.Count -eq 1 -and $d.Actions.Item(1).Type -eq 0) { $action = $d.Actions.Item(1) }
        $shape = $null -ne $action -and $triggerOK -and $d.RegistrationInfo.Description -ceq $r.Marker -and
            $d.Principal.RunLevel -eq 0 -and $d.Principal.LogonType -eq 3 -and !$d.Principal.GroupId -and
            (Resolve-Sid $d.Principal.UserId) -eq $sid -and $d.Settings.MultipleInstances -eq 2 -and
            $d.Settings.ExecutionTimeLimit -eq 'PT0S' -and !$d.Settings.AllowHardTerminate -and
            !$d.Settings.StopIfGoingOnBatteries -and !$d.Settings.DisallowStartIfOnBatteries -and
            $d.Settings.RestartCount -eq 0 -and $d.Settings.AllowDemandStart
        @{ XML=$task.Xml; Shape=[bool]$shape; State=[int]$task.State; LastResult=[int64]$task.LastTaskResult;
            Binary=$action.Path; Arguments=$action.Arguments; Directory=$action.WorkingDirectory;
            Autostart=($d.Triggers.Count -eq 1) } | ConvertTo-Json -Compress
        exit 0
    } else {
        if ($null -eq $task -or $task.Xml -cne $r.XML) { throw 'changed' }
        switch ($r.Op) {
            'start' {
                $instance = $task.Run($null)
                if ($null -eq $instance) { throw 'not started' }
            }
            'remove' {
                $task.Enabled = $false
                try {
                    if ($task.GetInstances(0).Count -ne 0) { throw 'active' }
                    $folder.DeleteTask($r.Name, 0)
                } catch {
                    if ($r.Enabled) { $task.Enabled = $true }
                    throw
                }
            }
            default { throw 'invalid operation' }
        }
    }
    '{}'
} catch {
    # Do not emit paths, task arguments or raw COM errors into client JSON.
    exit 1
}
