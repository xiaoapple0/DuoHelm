; 探针 P7 的 Windows NSIS 安装包（方案乙）：把外壳与 mock-daemon 装进同一目录，写开始菜单快捷方式与“应用和功能”卸载项。
!include "LogicLib.nsh"
; 构建：makensis /DSHELL=<shell.exe> /DDAEMON=<mock-daemon.exe> /DOUTFILE=<输出.exe> installer.nsi
; 签名属 P8，这里不签；WebView2 运行时只检查并提示，不内置引导程序（探针不访问外网）。
Unicode true
!define APP "DuoHelm Probe P7"
!define UNINST "Software\Microsoft\Windows\CurrentVersion\Uninstall\DuoHelmProbeP7"
!define WV2 "SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}"

Name "${APP}"
OutFile "${OUTFILE}"
InstallDir "$PROGRAMFILES64\DuoHelmProbeP7"
RequestExecutionLevel admin
SetCompressor /SOLID lzma

Page directory
Page instfiles
UninstPage uninstConfirm
UninstPage instfiles

Function .onInit
  SetRegView 64
  ReadRegStr $0 HKLM "${WV2}" "pv"
  ${If} $0 == ""
    ReadRegStr $0 HKCU "Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
  ${EndIf}
  ${If} $0 == ""
    MessageBox MB_OK|MB_ICONEXCLAMATION "未检测到 WebView2 运行时：外壳无法显示窗口。请先安装 Microsoft Edge WebView2 Runtime。" /SD IDOK
  ${EndIf}
FunctionEnd

; 卸载程序是独立进程，注册表视图要与安装时一致（64 位），否则 DeleteRegKey 删的是 32 位视图里不存在的键。
Function un.onInit
  SetRegView 64
FunctionEnd

Section "Install"
  SetOutPath "$INSTDIR"
  File "${SHELL}"
  File "${DAEMON}"
  WriteUninstaller "$INSTDIR\uninstall.exe"
  ; 快捷方式显式带 --state-dir（探针不使用默认路径）；这是打包形态的一部分，仅在用户手动点击时才会写这个目录。
  CreateDirectory "$SMPROGRAMS\${APP}"
  CreateShortcut "$SMPROGRAMS\${APP}\${APP}.lnk" "$INSTDIR\shell.exe" '--state-dir "$LOCALAPPDATA\DuoHelmProbeP7"'
  WriteRegStr HKLM "${UNINST}" "DisplayName" "${APP}"
  WriteRegStr HKLM "${UNINST}" "DisplayVersion" "0.0.1"
  WriteRegStr HKLM "${UNINST}" "Publisher" "DuoHelm probe"
  WriteRegStr HKLM "${UNINST}" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegDWORD HKLM "${UNINST}" "NoModify" 1
SectionEnd

Section "Uninstall"
  Delete "$INSTDIR\shell.exe"
  Delete "$INSTDIR\mock-daemon.exe"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"
  Delete "$SMPROGRAMS\${APP}\${APP}.lnk"
  RMDir "$SMPROGRAMS\${APP}"
  DeleteRegKey HKLM "${UNINST}"
SectionEnd
