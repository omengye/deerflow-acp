using System;
using System.ComponentModel;
using System.Diagnostics;
using System.Drawing;
using System.IO;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using System.Windows.Forms;

namespace DeerFlow.Buzz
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
                string directory = AppDomain.CurrentDomain.BaseDirectory;
                string config = Path.Combine(directory, "adapter.toml");
                if (args.Length == 2 && args[0] == "--config")
                    config = Path.GetFullPath(args[1]);
                else if (args.Length != 0)
                    throw new ArgumentException("用法：BuzzTray.exe [--config 配置文件路径]");

                string key;
                using (var sha = SHA256.Create())
                    key = BitConverter.ToString(sha.ComputeHash(Encoding.UTF8.GetBytes(config.ToUpperInvariant())));
                bool first;
                using (var instance = new Mutex(false, @"Local\DeerFlow.BuzzTray." + key, out first))
                {
                    if (!first) return 0;
                    if (!File.Exists(config))
                        throw new FileNotFoundException("找不到 Buzz 配置文件。请从 adapter.example.toml 创建配置。\n" + config);
                    return Run(directory, config);
                }
            }
            catch (Exception error)
            {
                MessageBox.Show(error.Message, "Buzz 适配器", MessageBoxButtons.OK, MessageBoxIcon.Warning);
                return 1;
            }
        }

        private static int Run(string directory, string config)
        {
            // Source builds put the current worker in bin. The ZIP ships it beside the tray.
            string worker = Path.Combine(directory, "bin", "buzz-deerflow-adapter.exe");
            if (!File.Exists(worker)) worker = Path.Combine(directory, "buzz-deerflow-adapter.exe");
            if (!File.Exists(worker)) throw new FileNotFoundException("找不到 buzz-deerflow-adapter.exe，请重新构建或解压 Buzz 适配器。");

            string profile = Path.GetDirectoryName(config);
            var start = new ProcessStartInfo(worker, "--exit-on-stdin-close --config \"" + config + "\"")
            {
                WorkingDirectory = profile,
                UseShellExecute = false,
                CreateNoWindow = true,
                RedirectStandardInput = true,
                RedirectStandardError = true
            };
            using (var artwork = typeof(Program).Assembly.GetManifestResourceStream("BuzzTray.ico"))
            using (var icon = new Icon(artwork, SystemInformation.SmallIconSize))
            using (var log = OpenLog(profile))
            using (var adapter = Process.Start(start))
            {
                Stream lifetime = adapter.StandardInput.BaseStream;
                Task logging = CaptureLog(adapter.StandardError.BaseStream, log, lifetime);
                try
                {
                    using (var tray = new TrayContext(adapter, lifetime, icon, log.Name))
                        Application.Run(tray);
                }
                finally
                {
                    lifetime.Dispose();
                    adapter.WaitForExit();
                    logging.GetAwaiter().GetResult();
                }
                if (adapter.ExitCode != 0)
                    throw new InvalidOperationException("Buzz 适配器已停止，退出码为 " + adapter.ExitCode + "。\n日志文件：" + log.Name);
                return 0;
            }
        }

        private static FileStream OpenLog(string profile)
        {
            string name = String.Format("buzz-{0:yyyyMMdd-HHmmss-fff}-{1}.log", DateTime.Now, Process.GetCurrentProcess().Id);
            try { return CreateLog(Path.Combine(profile, "data", "logs"), name); }
            catch (UnauthorizedAccessException)
            {
                return CreateLog(Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData),
                    "DeerFlow", "Buzz", "logs"), name);
            }
        }

        private static FileStream CreateLog(string directory, string name)
        {
            Directory.CreateDirectory(directory);
            return new FileStream(Path.Combine(directory, name), FileMode.CreateNew, FileAccess.Write, FileShare.Read, 1, true);
        }

        private static async Task CaptureLog(Stream stderr, Stream log, Stream lifetime)
        {
            IOException failure;
            try { await stderr.CopyToAsync(log).ConfigureAwait(false); return; }
            catch (IOException error) { failure = error; }
            // Let the worker finish its shutdown even if the disk fills.
            lifetime.Dispose();
            await stderr.CopyToAsync(Stream.Null).ConfigureAwait(false);
            throw new IOException("写入 Buzz 日志失败。", failure);
        }
    }

    internal sealed class TrayContext : ApplicationContext
    {
        private readonly NotifyIcon icon = new NotifyIcon();
        private readonly ContextMenuStrip menu = new ContextMenuStrip();
        private readonly System.Windows.Forms.Timer monitor = new System.Windows.Forms.Timer();

        internal TrayContext(Process adapter, Stream lifetime, Icon artwork, string logPath)
        {
            menu.Items.Add("查看日志", null, delegate
            {
                try
                {
                    Process.Start(new ProcessStartInfo(Path.Combine(Environment.SystemDirectory, "notepad.exe"),
                        "\"" + logPath + "\"") { UseShellExecute = false }).Dispose();
                }
                catch (Win32Exception error)
                {
                    MessageBox.Show(error.Message + "\n" + logPath, "Buzz 日志", MessageBoxButtons.OK, MessageBoxIcon.Warning);
                }
            });
            menu.Items.Add("退出", null, delegate(object sender, EventArgs args)
            {
                ((ToolStripItem)sender).Enabled = false;
                icon.Text = "Buzz 正在退出";
                lifetime.Dispose();
            });
            icon.Icon = artwork;
            icon.Text = "Buzz · DeerFlow";
            icon.ContextMenuStrip = menu;
            icon.Visible = true;
            monitor.Interval = 400;
            monitor.Tick += delegate { if (adapter.HasExited) ExitThread(); };
            monitor.Start();
        }

        protected override void Dispose(bool disposing)
        {
            if (disposing)
            {
                monitor.Dispose();
                icon.Visible = false;
                icon.Dispose();
                menu.Dispose();
            }
            base.Dispose(disposing);
        }
    }
}
