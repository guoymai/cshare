; cshare Windows 安装包（Inno Setup 6）
; 编译：ISCC.exe winapp\installer\cshare.iss   或  .\winapp\build.ps1

#define MyAppName "cshare"
#ifndef MyAppVersion
#define MyAppVersion "0.8.0"
#endif
#define MyAppPublisher "cshare"
#define MyAppExeName "cshare-panel.exe"

[Setup]
AppId={{8E6F3B2C-4A1D-4C7E-9B7A-2D5C9F1C4E21}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
AppVerName={#MyAppName} {#MyAppVersion}
AppPublisher={#MyAppPublisher}
DefaultDirName={autopf}\{#MyAppName}
DefaultGroupName={#MyAppName}
DisableProgramGroupPage=yes
; 默认按当前用户安装（无需管理员），也允许用户选择为所有用户安装
PrivilegesRequired=lowest
PrivilegesRequiredOverridesAllowed=dialog
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
OutputDir=..\..\dist
OutputBaseFilename=cshare-windows-setup
SetupIconFile=..\app.ico
UninstallDisplayIcon={app}\{#MyAppExeName}
UninstallDisplayName={#MyAppName} 管理面板
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
CloseApplications=yes
RestartApplications=no

[Languages]
Name: "chinesesimplified"; MessagesFile: "ChineseSimplified.isl"
Name: "english"; MessagesFile: "compiler:Default.isl"

[Tasks]
Name: "desktopicon"; Description: "创建桌面快捷方式"; GroupDescription: "附加任务："; Flags: checkedonce
Name: "autostart"; Description: "登录 Windows 时自动启动 cshare 服务"; GroupDescription: "附加任务："; Flags: unchecked

[Files]
Source: "..\..\dist\cshare-panel.exe"; DestDir: "{app}"; Flags: ignoreversion
Source: "..\..\dist\cshare-cli.exe"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{group}\cshare 管理面板"; Filename: "{app}\{#MyAppExeName}"; IconFilename: "{app}\{#MyAppExeName}"
Name: "{group}\卸载 cshare"; Filename: "{uninstallexe}"
Name: "{autodesktop}\cshare 管理面板"; Filename: "{app}\{#MyAppExeName}"; IconFilename: "{app}\{#MyAppExeName}"; Tasks: desktopicon
Name: "{userstartup}\cshare 管理面板"; Filename: "{app}\{#MyAppExeName}"; IconFilename: "{app}\{#MyAppExeName}"; Tasks: autostart

[Run]
Filename: "{app}\{#MyAppExeName}"; Description: "启动 cshare 管理面板"; Flags: nowait postinstall skipifsilent

[UninstallRun]
Filename: "{sys}\taskkill.exe"; Parameters: "/F /IM {#MyAppExeName}"; Flags: runhidden; RunOnceId: "StopPanel"

[UninstallDelete]
Type: filesandordirs; Name: "{userappdata}\cshare"