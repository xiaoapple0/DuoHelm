; DuoHelm Windows NSIS 安装包（Issue #87 P8.3a-1）：桌面版（PRODUCT=desktop）与独立网关版（PRODUCT=gateway）共用本脚本。
;
; 构建（不要手工调用，经 packaging/build.mjs --format nsis；它负责暂存目录、版本号校验与可选签名）：
;   makensis /DPRODUCT=<desktop|gateway> /DVERSION=<SemVer> /DVERSION_NUM=<X.Y.Z.0> /DSTAGE=<暂存目录> /DOUTFILE=<输出.exe> installer.nsi
;
; 来自探针 P7c 的实测坑点（正式脚本直接规避）：
;   * 安装与卸载程序都必须 SetRegView 64；un.onInit 要单独设，否则 64 位卸载项在 32 位视图里删不掉而残留；
;   * 静默卸载同步等待须用 `uninstall.exe /S _?=<安装目录>`（否则卸载程序把自己拷到临时目录后立即返回）；
;   * WebView2 运行时只做检测与提示，不内置引导程序、不联网下载（桌面版）。
; 与更新器的约定（internal/update 的 nsis 渠道）：命令行 `<安装包> /S /D=<目录>` 静默安装，/D= 必须是最后一个参数；
;   安装目录里必须有安装渠道标记 .duohelm-install-channel（内容 nsis，随暂存目录一起装入），更新器据此识别渠道。
;
; 卸载只删除“本安装包放进去的”东西：根目录文件逐个 Delete，三个自有子目录（plugins、wheels、python）整体 RMDir /r，
; 绝不对 $INSTDIR 本身 RMDir /r——用户可能把安装目录选在别人的目录上。

Unicode true
!include "LogicLib.nsh"
!include "x64.nsh"

!ifndef PRODUCT
  !error "必须 /DPRODUCT=desktop 或 /DPRODUCT=gateway"
!endif
!ifndef VERSION
  !error "必须 /DVERSION=<SemVer>"
!endif
!ifndef VERSION_NUM
  !error "必须 /DVERSION_NUM=<X.Y.Z.0>"
!endif
!ifndef STAGE
  !error "必须 /DSTAGE=<暂存目录>"
!endif
!ifndef OUTFILE
  !error "必须 /DOUTFILE=<输出.exe>"
!endif

!if "${PRODUCT}" == "desktop"
  !define APP "DuoHelm"
  !define APPDIR "DuoHelm"
  !define REGKEY "Software\DuoHelm"
  !define UNINST "Software\Microsoft\Windows\CurrentVersion\Uninstall\DuoHelm"
!else if "${PRODUCT}" == "gateway"
  !define APP "DuoHelm Gateway"
  !define APPDIR "DuoHelm Gateway"
  !define REGKEY "Software\DuoHelmGateway"
  !define UNINST "Software\Microsoft\Windows\CurrentVersion\Uninstall\DuoHelmGateway"
!else
  !error "PRODUCT 只能是 desktop 或 gateway"
!endif

!define WV2 "SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}"
!define WV2_USER "Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}"

Name "${APP}"
OutFile "${OUTFILE}"
InstallDir "$PROGRAMFILES64\${APPDIR}"
RequestExecutionLevel admin
SetCompressor /SOLID lzma
SetCompressorDictSize 64

VIProductVersion "${VERSION_NUM}"
VIAddVersionKey "ProductName" "${APP}"
VIAddVersionKey "ProductVersion" "${VERSION}"
VIAddVersionKey "FileVersion" "${VERSION}"
VIAddVersionKey "FileDescription" "${APP} 安装程序"
VIAddVersionKey "LegalCopyright" "DuoHelm"

Page directory
Page instfiles
UninstPage uninstConfirm
UninstPage instfiles

Function .onInit
  ; 64 位视图必须在读写任何注册表之前设置（安装、卸载两侧口径一致）。
  SetRegView 64
  ${IfNot} ${RunningX64}
    MessageBox MB_OK|MB_ICONSTOP "${APP} 只支持 64 位 Windows。" /SD IDOK
    SetErrorLevel 3
    Abort
  ${EndIf}
  ; 更新器与手工重装：没有显式 /D= 时沿用上次的安装目录，避免在默认目录再装一份。
  ${If} $INSTDIR == "$PROGRAMFILES64\${APPDIR}"
    ReadRegStr $0 HKLM "${REGKEY}" "InstallDir"
    ${If} $0 != ""
      StrCpy $INSTDIR $0
    ${EndIf}
  ${EndIf}
!if "${PRODUCT}" == "desktop"
  ReadRegStr $0 HKLM "${WV2}" "pv"
  ${If} $0 == ""
    ReadRegStr $0 HKCU "${WV2_USER}" "pv"
  ${EndIf}
  ${If} $0 == ""
    MessageBox MB_OK|MB_ICONEXCLAMATION "未检测到 WebView2 运行时：${APP} 无法显示窗口。请先安装 Microsoft Edge WebView2 Runtime（https://developer.microsoft.com/microsoft-edge/webview2/）。" /SD IDOK
  ${EndIf}
!endif
FunctionEnd

; 卸载程序是独立进程，注册表视图与开始菜单上下文要与安装时一致。
Function un.onInit
  SetRegView 64
  SetShellVarContext all
FunctionEnd

; 升级时把可能仍被占用的可执行文件改名让开（Windows 允许重命名正在运行的 exe；下次安装或卸载时清掉 *.old）。
!macro AsideExe NAME
  IfFileExists "$INSTDIR\${NAME}" 0 +2
    Rename "$INSTDIR\${NAME}" "$INSTDIR\${NAME}.old"
!macroend

Section "Install"
  SetRegView 64
  SetShellVarContext all
  SetOutPath "$INSTDIR"

  ; 升级：先请求旧内核有序退出（失败或没有内核都忽略），再把可执行文件改名让开。
  IfFileExists "$INSTDIR\duohelm.exe" 0 skip_shutdown
    nsExec::Exec '"$INSTDIR\duohelm.exe" shutdown --wait 30s'
    Pop $0
  skip_shutdown:
  Delete "$INSTDIR\*.old"
  !insertmacro AsideExe "duohelm.exe"
  !insertmacro AsideExe "duohelm-desktop.exe"
  !insertmacro AsideExe "duohelm-gateway.exe"
  !insertmacro AsideExe "uv.exe"
  ; 三个自有子目录整体换新，不留旧版本的残余文件。
  RMDir /r "$INSTDIR\plugins"
  RMDir /r "$INSTDIR\wheels"
  RMDir /r "$INSTDIR\python"

!if "${PRODUCT}" == "desktop"
  File "${STAGE}\duohelm-desktop.exe"
  File "${STAGE}\duohelm.exe"
!else
  File "${STAGE}\duohelm-gateway.exe"
  File "${STAGE}\setup-plugin.cmd"
!endif
  File "${STAGE}\uv.exe"
  File "${STAGE}\.duohelm-install-channel"
  File "${STAGE}\LICENSE"
  File "${STAGE}\README.txt"
  File /r "${STAGE}\plugins"
  File /r "${STAGE}\wheels"
  File /r "${STAGE}\python"
  WriteUninstaller "$INSTDIR\uninstall.exe"

!if "${PRODUCT}" == "gateway"
  ; 网关宿主没有内置环境准备（--plugin-dir 要求插件目录里已有 .venv）：安装时用随附 uv 与内置 Python 离线建好。
  DetailPrint "准备网关插件环境（离线）…"
  nsExec::ExecToLog '"$SYSDIR\cmd.exe" /D /C ""$INSTDIR\setup-plugin.cmd""'
  Pop $0
  ${If} $0 != 0
    SetErrorLevel 2
    Abort "插件环境准备失败（setup-plugin.cmd 退出码 $0）。"
  ${EndIf}
!else
  ; 桌面版：外壳拉起内核时让内核在首次启动插件前离线建环境（环境放用户数据目录，安装目录保持只读）。
  CreateDirectory "$SMPROGRAMS\${APP}"
  CreateShortcut "$SMPROGRAMS\${APP}\${APP}.lnk" "$INSTDIR\duohelm-desktop.exe" '--plugins-dir "$INSTDIR\plugins" --daemon-arg=--auto-setup-venv --daemon-arg=--offline-venv "--daemon-arg=--wheel-dir=$INSTDIR\wheels" "--daemon-arg=--python-dir=$INSTDIR\python"' "$INSTDIR\duohelm-desktop.exe" 0
!endif

  WriteRegStr HKLM "${REGKEY}" "InstallDir" "$INSTDIR"
  WriteRegStr HKLM "${UNINST}" "DisplayName" "${APP}"
  WriteRegStr HKLM "${UNINST}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKLM "${UNINST}" "Publisher" "DuoHelm"
  WriteRegStr HKLM "${UNINST}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKLM "${UNINST}" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegStr HKLM "${UNINST}" "QuietUninstallString" '"$INSTDIR\uninstall.exe" /S'
  WriteRegDWORD HKLM "${UNINST}" "NoModify" 1
  WriteRegDWORD HKLM "${UNINST}" "NoRepair" 1
SectionEnd

Section "Uninstall"
  SetRegView 64
  SetShellVarContext all
  ; 先请求内核有序退出，避免它占着文件导致删不干净。
  IfFileExists "$INSTDIR\duohelm.exe" 0 un.skip_shutdown
    nsExec::Exec '"$INSTDIR\duohelm.exe" shutdown --wait 30s'
    Pop $0
  un.skip_shutdown:

!if "${PRODUCT}" == "desktop"
  Delete "$INSTDIR\duohelm-desktop.exe"
  Delete "$INSTDIR\duohelm.exe"
  Delete "$SMPROGRAMS\${APP}\${APP}.lnk"
  RMDir "$SMPROGRAMS\${APP}"
!else
  Delete "$INSTDIR\duohelm-gateway.exe"
  Delete "$INSTDIR\setup-plugin.cmd"
!endif
  Delete "$INSTDIR\uv.exe"
  Delete "$INSTDIR\.duohelm-install-channel"
  Delete "$INSTDIR\LICENSE"
  Delete "$INSTDIR\README.txt"
  Delete "$INSTDIR\*.old"
  RMDir /r "$INSTDIR\plugins"
  RMDir /r "$INSTDIR\wheels"
  RMDir /r "$INSTDIR\python"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"
  DeleteRegKey HKLM "${UNINST}"
  DeleteRegKey HKLM "${REGKEY}"
SectionEnd
