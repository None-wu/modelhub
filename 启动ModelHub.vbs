' ModelHub launcher: start gateway hidden if not running, then open panel
Option Explicit
Dim sh, fso, appDir, exePath, url, i, running
Set sh = CreateObject("WScript.Shell")
Set fso = CreateObject("Scripting.FileSystemObject")
appDir = fso.GetParentFolderName(WScript.ScriptFullName)
exePath = appDir & "\modelhub.exe"
url = "http://127.0.0.1:9400/"

If Not fso.FileExists(exePath) Then
  MsgBox "modelhub.exe not found in " & appDir, 48, "ModelHub"
  WScript.Quit 1
End If

running = False
On Error Resume Next
Dim svc
Set svc = GetObject("winmgmts:\\.\root\cimv2")
Dim col
Set col = svc.ExecQuery("select ProcessId from Win32_Process where Name='modelhub.exe'")
If Err.Number = 0 Then
  If col.Count > 0 Then running = True
End If
Err.Clear
On Error Goto 0

If Not running Then
  sh.CurrentDirectory = appDir
  sh.Run """" & exePath & """", 0, False
  WScript.Sleep 2500
End If

sh.Run url, 1, False
