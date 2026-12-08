using System;
using System.ComponentModel;
using System.Diagnostics;
using System.Drawing;
using System.IO;
using System.Runtime.InteropServices;
using System.Security.Cryptography;
using System.Text.RegularExpressions;
using System.Threading;
using System.Threading.Tasks;
using System.Windows.Forms;

namespace DeerFlow.CuaTray
{
    internal static class Program
    {
        [STAThread]
        private static int Main(string[] args)
        {
            Application.EnableVisualStyles();
            Application.SetCompatibleTextRenderingDefault(false);
            try
            {
                if (args.Length == 0 && UseLogonTask()) return 0;
                if (args.Length > 2)
                    throw new ArgumentException("用法：CuaDriverTray.exe [cua-driver.exe 的完整路径 [本地管道]]");
                string executable = args.Length > 0 ? args[0] : Path.Combine(
                    Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData),
                    @"Programs\Cua\cua-driver\bin\cua-driver.exe");
                var driver = new Driver(executable, args.Length == 2 ? args[1] : null);
                bool first;
                using (var instance = new Mutex(false, driver.MutexName, out first))
                {
                    if (!first) return 0;
                    driver.CheckAvailable();
                    using (Process server = driver.StartServer())
                    {
                        try
                        {
                            using (var tray = new TrayContext(driver, server))
                                Application.Run(tray);
                        }
                        finally
                        {
                            driver.StopOwned(server);
                        }
                    }
                }
                return Environment.ExitCode;
            }
            catch (Exception error)
            {
                MessageBox.Show(error.Message, "CUA Driver", MessageBoxButtons.OK, MessageBoxIcon.Warning);
                return 1;
            }
        }

        // Explorer launches with no arguments. The scheduled action always passes
        // the original driver path, so it starts the server directly at its run level.
        private static bool UseLogonTask()
        {
            dynamic scheduler = Activator.CreateInstance(Type.GetTypeFromProgID("Schedule.Service", true));
            scheduler.Connect();
            dynamic task;
            try { task = scheduler.GetFolder(@"\").GetTask("cua-driver-serve"); }
            catch (FileNotFoundException) { return false; } // The task is optional for standalone use.
            dynamic actions = task.Definition.Actions;
            if (actions.Count != 1 || actions.Item(1).Type != 0) return false;
            dynamic action = actions.Item(1);
            string path = action.Path;
            string installRoot = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.ProgramFiles),
                @"DeerFlow\CuaDriverTray") + Path.DirectorySeparatorChar;
            string setup = Path.Combine(AppDomain.CurrentDomain.BaseDirectory, "Set-TrayTask.ps1");
            bool isTray = path.StartsWith(installRoot, StringComparison.OrdinalIgnoreCase) &&
                String.Equals(Path.GetFileName(path), "CuaDriverTray.exe", StringComparison.OrdinalIgnoreCase);
            if (isTray)
            {
                if (!File.Exists(setup) || IsInstalledBuild(path))
                {
                    task.Run(null);
                    return true;
                }
            }
            else if (!String.Equals(Path.GetFileName(path), "cua-driver.exe", StringComparison.OrdinalIgnoreCase) ||
                !String.Equals(((string)action.Arguments ?? "").Trim(), "serve", StringComparison.OrdinalIgnoreCase) ||
                !File.Exists(setup)) return false;

            string prompt = isTray ? "将已安装的 CUA 托盘更新为此版本并重启驱动？" : "将现有 CUA 登录任务切换到托盘并立即重启驱动？";
            if (MessageBox.Show(prompt + "\n\nWindows 将请求管理员确认。",
                "CUA Driver", MessageBoxButtons.YesNo, MessageBoxIcon.Question) != DialogResult.Yes) return true;
            var start = new ProcessStartInfo(Path.Combine(Environment.SystemDirectory, @"WindowsPowerShell\v1.0\powershell.exe"),
                "-NoProfile -NonInteractive -File \"" + setup + "\" -Restart")
            {
                UseShellExecute = true, Verb = "runas", WindowStyle = ProcessWindowStyle.Hidden
            };
            try
            {
                using (Process install = Process.Start(start))
                {
                    install.WaitForExit();
                    if (install.ExitCode != 0) throw new InvalidOperationException("CUA 登录任务切换失败。");
                }
            }
            catch (Win32Exception error) { if (error.NativeErrorCode != 1223) throw; } // UAC cancelled.
            return true;
        }

        private static bool IsInstalledBuild(string installedPath)
        {
            // Set-TrayTask.ps1 installs each build in a directory named after its SHA-256.
            using (var sha = SHA256.Create())
            using (var file = File.OpenRead(typeof(Program).Assembly.Location))
            {
                string hash = BitConverter.ToString(sha.ComputeHash(file)).Replace("-", "");
                return String.Equals(hash, Path.GetFileName(Path.GetDirectoryName(installedPath)),
                    StringComparison.OrdinalIgnoreCase);
            }
        }
    }

    internal sealed class Driver
    {
        private const string PipePrefix = @"\\.\pipe\";
        private readonly string executable;
        private readonly string socketArgument;
        internal readonly string MutexName;

        internal Driver(string executable, string socket)
        {
            if (!Path.IsPathRooted(executable) || !File.Exists(executable) ||
                !String.Equals(Path.GetFileName(executable), "cua-driver.exe", StringComparison.OrdinalIgnoreCase))
                throw new FileNotFoundException("找不到 CUA Driver 程序：" + executable);
            this.executable = executable;
            string endpoint = socket ?? PipePrefix + "cua-driver";
            if (!endpoint.StartsWith(PipePrefix, StringComparison.OrdinalIgnoreCase) ||
                !Regex.IsMatch(endpoint.Substring(PipePrefix.Length), @"\A[a-zA-Z0-9._-]{1,128}\z"))
                throw new ArgumentException("需要本地命名管道路径。");
            socketArgument = socket == null ? "" : " --socket \"" + socket + "\"";
            MutexName = @"Local\DeerFlow.CuaDriverTray." + endpoint.Substring(PipePrefix.Length).ToLowerInvariant();
        }

        private ProcessStartInfo Command(string verb)
        {
            return new ProcessStartInfo(executable, verb + socketArgument)
            {
                UseShellExecute = false,
                CreateNoWindow = true
            };
        }

        private string Query(string verb, out int exitCode)
        {
            var info = Command(verb);
            info.RedirectStandardOutput = true;
            info.RedirectStandardError = true;
            using (Process command = Process.Start(info))
            {
                var stdout = command.StandardOutput.ReadToEndAsync();
                var stderr = command.StandardError.ReadToEndAsync();
                if (!command.WaitForExit(5000))
                {
                    if (!command.HasExited) command.Kill();
                    throw new TimeoutException("CUA Driver 响应超时：" + verb);
                }
                exitCode = command.ExitCode;
                return (stdout.Result + "\n" + stderr.Result).Trim();
            }
        }

        internal void CheckAvailable()
        {
            int code;
            string status = Query("status", out code);
            if (code == 0)
                throw new InvalidOperationException("CUA Driver 已在此管道运行。请先退出原实例，再启动托盘程序。");
            if (status.IndexOf("daemon is not running", StringComparison.OrdinalIgnoreCase) < 0)
                throw new InvalidOperationException("无法确认 CUA 管道是否可用。\n" + status);
        }

        internal Process StartServer()
        {
            return Process.Start(Command("serve"));
        }

        internal void StopOwned(Process server)
        {
            if (server.HasExited) return;
            try
            {
                int code;
                string status = Query("status", out code);
                var pid = Regex.Match(status, @"(?m)^\s*pid:\s*(\d+)\s*$");
                int owner;
                if (code == 0 && Int32.TryParse(pid.Groups[1].Value, out owner) &&
                    owner == server.Id && !server.HasExited)
                {
                    Query("stop", out code);
                    if (server.WaitForExit(4000)) return;
                }
            }
            catch (TimeoutException) { }
            finally
            {
                // The endpoint can disappear or change owners during shutdown.
                // The retained process handle always identifies our own server.
                if (!server.HasExited)
                {
                    try { server.Kill(); }
                    catch (InvalidOperationException) { if (!server.HasExited) throw; }
                    if (!server.WaitForExit(4000))
                        throw new TimeoutException("等待 CUA Driver 退出超时。");
                }
            }
        }
    }

    internal sealed class TrayContext : ApplicationContext
    {
        private readonly Driver driver;
        private readonly Process server;
        private readonly Icon appIcon = LoadSmallIcon();
        private readonly ContextMenuStrip menu = new ContextMenuStrip();
        private readonly NotifyIcon icon = new NotifyIcon();
        private readonly System.Windows.Forms.Timer monitor = new System.Windows.Forms.Timer();

        [DllImport("shell32.dll", CharSet = CharSet.Unicode)]
        private static extern uint ExtractIconEx(string file, int index, IntPtr large, out IntPtr small, uint count);
        [DllImport("user32.dll")]
        private static extern bool DestroyIcon(IntPtr icon);

        private static Icon LoadSmallIcon()
        {
            IntPtr handle;
            ExtractIconEx(typeof(TrayContext).Assembly.Location, 0, IntPtr.Zero, out handle, 1);
            if (handle == IntPtr.Zero) return null;
            try
            {
                using (var small = Icon.FromHandle(handle))
                    return (Icon)small.Clone();
            }
            finally { DestroyIcon(handle); }
        }

        internal TrayContext(Driver driver, Process server)
        {
            this.driver = driver;
            this.server = server;
            menu.Items.Add("退出", null, ExitClicked);
            icon.Icon = appIcon ?? SystemIcons.Application;
            icon.Text = "CUA Driver";
            icon.ContextMenuStrip = menu;
            icon.Visible = true;
            monitor.Interval = 500;
            monitor.Tick += CheckServer;
            monitor.Start();
        }

        private void CheckServer(object sender, EventArgs args)
        {
            if (!server.HasExited) return;
            monitor.Stop();
            if (server.ExitCode != 0)
            {
                Environment.ExitCode = 1;
                MessageBox.Show("CUA Driver 已退出，退出码为 " + server.ExitCode + "。", "CUA Driver",
                    MessageBoxButtons.OK, MessageBoxIcon.Warning);
            }
            ExitThread();
        }

        private async void ExitClicked(object sender, EventArgs args)
        {
            if (!monitor.Enabled) return;
            monitor.Stop();
            menu.Items[0].Enabled = false;
            icon.Text = "CUA Driver 正在退出";
            try
            {
                await Task.Run(() => driver.StopOwned(server));
            }
            catch (Exception error)
            {
                if (!server.HasExited)
                {
                    MessageBox.Show(error.Message, "CUA Driver", MessageBoxButtons.OK, MessageBoxIcon.Warning);
                    menu.Items[0].Enabled = true;
                    icon.Text = "CUA Driver";
                    monitor.Start();
                    return;
                }
            }
            ExitThread();
        }

        protected override void Dispose(bool disposing)
        {
            if (disposing)
            {
                monitor.Dispose();
                icon.Visible = false;
                icon.Dispose();
                menu.Dispose();
                if (appIcon != null) appIcon.Dispose();
            }
            base.Dispose(disposing);
        }
    }
}
