# Prints one PDF label silently on a named Windows printer, with no PDF program
# installed: Windows' own PDF engine (Windows.Data.Pdf) draws each page at the
# printer's own resolution and System.Drawing sends it to the printer driver.
# On a label printer the page is sized and fitted to a 4x6 label; on a page
# printer the label prints at its real 4x6 size in the top-left corner.
#
# With -Worker it stays open and takes orders on its input, one line each: a
# label is made ready (drawn) ahead of time and printed later without the wait.
param([string]$Pdf, [string]$Printer, [int]$Label, [switch]$Worker)
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Drawing
Add-Type -AssemblyName System.Runtime.WindowsRuntime
[void][Windows.Storage.StorageFile, Windows.Storage, ContentType = WindowsRuntime]
[void][Windows.Data.Pdf.PdfDocument, Windows.Data.Pdf, ContentType = WindowsRuntime]
[void][Windows.Data.Pdf.PdfPageRenderOptions, Windows.Data.Pdf, ContentType = WindowsRuntime]
[void][Windows.Storage.Streams.InMemoryRandomAccessStream, Windows.Storage.Streams, ContentType = WindowsRuntime]

$ext = [System.WindowsRuntimeSystemExtensions].GetMethods()
$asTaskOp = $ext | Where-Object { $_.Name -eq 'AsTask' -and $_.IsGenericMethod -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation`1' } | Select-Object -First 1
$asTaskAct = $ext | Where-Object { $_.Name -eq 'AsTask' -and -not $_.IsGenericMethod -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncAction' } | Select-Object -First 1
function Wait-Op($op, [Type]$type) { $t = $asTaskOp.MakeGenericMethod($type).Invoke($null, @($op)); $t.Wait(); return $t.Result }
function Wait-Act($act) { $asTaskAct.Invoke($null, @($act)).Wait() }

# Sizes are in 1/100 inch. Label rolls are 4 inches wide and 6 to 6.75 long: the printer's own
# setting says which one is loaded, so it is kept. Otherwise the driver's 4x6, or a custom 4x6.
function Select-LabelPaper($current, $sizes) {
  if ($current -and [math]::Abs($current.Width - 400) -le 12 -and $current.Height -ge 588 -and $current.Height -le 680) { return $current }
  $size = $sizes | Where-Object { [math]::Abs($_.Width - 400) -le 12 -and [math]::Abs($_.Height - 600) -le 12 } | Select-Object -First 1
  if ($size) { return $size }
  return New-Object System.Drawing.Printing.PaperSize('4x6', 400, 600)
}

$script:screenScale = 1.0
function Read-PdfPage($page, $width, $height) {
  $opts = New-Object Windows.Data.Pdf.PdfPageRenderOptions
  $opts.DestinationWidth = [uint32][math]::Round($width / $script:screenScale)
  $opts.DestinationHeight = [uint32][math]::Round($height / $script:screenScale)
  $stream = New-Object Windows.Storage.Streams.InMemoryRandomAccessStream
  Wait-Act ($page.RenderToStreamAsync($stream, $opts))
  [void]$stream.Seek(0)
  $net = [System.IO.WindowsRuntimeStreamExtensions]::AsStreamForRead($stream)
  $ms = New-Object System.IO.MemoryStream
  $net.CopyTo($ms)
  $ms.Position = 0
  return [System.Drawing.Image]::FromStream($ms)
}

# Reads the printer's settings and draws the label; nothing is sent to the printer.
function New-LabelJob([string]$Pdf, [string]$Printer, [int]$Label) {
  $pd = New-Object System.Drawing.Printing.PrintDocument
  $pd.PrinterSettings.PrinterName = $Printer
  if (-not $pd.PrinterSettings.IsValid) { throw "No printer named '$Printer' is installed." }
  $pd.DocumentName = 'USCF label'
  $pd.PrintController = New-Object System.Drawing.Printing.StandardPrintController   # no progress window
  $pd.DefaultPageSettings.Margins = New-Object System.Drawing.Printing.Margins(0, 0, 0, 0)
  if ($Label -eq 1) {
    $pd.DefaultPageSettings.PaperSize = Select-LabelPaper $pd.DefaultPageSettings.PaperSize $pd.PrinterSettings.PaperSizes
    $pd.DefaultPageSettings.Landscape = $false
  }

  # Draw the label at the printer's real resolution so bars stay crisp (no resampling).
  $measure = $pd.PrinterSettings.CreateMeasurementGraphics($pd.DefaultPageSettings)
  $dpi = [int]$measure.DpiX
  $measure.Dispose()
  if ($dpi -lt 150) { $dpi = 203 }

  $file = Wait-Op ([Windows.Storage.StorageFile]::GetFileFromPathAsync($Pdf)) ([Windows.Storage.StorageFile])
  $doc = Wait-Op ([Windows.Data.Pdf.PdfDocument]::LoadFromFileAsync($file)) ([Windows.Data.Pdf.PdfDocument])
  $pages = New-Object System.Collections.ArrayList
  for ($i = 0; $i -lt $doc.PageCount; $i++) {
    $page = $doc.GetPage([uint32]$i)
    # Page size is in 1/96 inch.
    $width = [math]::Round($page.Size.Width * $dpi / 96)
    $height = [math]::Round($page.Size.Height * $dpi / 96)
    $img = Read-PdfPage $page $width $height
    if ([math]::Abs($img.Width - $width) -gt 1) {
      # Windows enlarges the picture by the screen's scaling (150% on many laptops): learn it once, then ask for less.
      $script:screenScale = $script:screenScale * $img.Width / $width
      $img.Dispose()
      $img = Read-PdfPage $page $width $height
    }
    [void]$pages.Add($img)
    $page.Dispose()
  }
  if ($pages.Count -eq 0) { throw 'The label PDF has no pages.' }
  $doc = $null
  return [pscustomobject]@{ Doc = $pd; Pages = $pages; Dpi = $dpi; Label = $Label; At = [DateTime]::UtcNow }
}

function Send-LabelJob($job) {
  $script:pages = $job.Pages
  $script:n = 0
  $script:dpi = $job.Dpi
  $script:label = $job.Label
  $pd = $job.Doc
  $pd.add_PrintPage({
    param($sender, $e)
    $img = $script:pages[$script:n]
    $g = $e.Graphics
    $g.InterpolationMode = [System.Drawing.Drawing2D.InterpolationMode]::NearestNeighbor
    $g.PixelOffsetMode = [System.Drawing.Drawing2D.PixelOffsetMode]::Half
    # Sizes in 1/100 inch; the page origin sits at the printer's hard margin.
    $w = $img.Width * 100.0 / $script:dpi
    $h = $img.Height * 100.0 / $script:dpi
    $pw = $e.PageBounds.Width; $ph = $e.PageBounds.Height
    if ($script:label -eq 1) {
      $scale = [math]::Min($pw / $w, $ph / $h)
      $x = ($pw - $w * $scale) / 2; $y = ($ph - $h * $scale) / 2
    } else {
      $scale = [math]::Min(1.0, [math]::Min(($pw - 50) / $w, ($ph - 50) / $h))
      $x = 25; $y = 25
    }
    $x -= $e.PageSettings.HardMarginX; $y -= $e.PageSettings.HardMarginY
    $g.DrawImage($img, [single]$x, [single]$y, [single]($w * $scale), [single]($h * $scale))
    $script:n++
    $e.HasMorePages = $script:n -lt $script:pages.Count
  })
  $pd.Print()
}

function Remove-LabelJob($job) { foreach ($img in $job.Pages) { $img.Dispose() }; $job.Doc.Dispose() }

if (-not $Worker) {
  $job = New-LabelJob $Pdf $Printer $Label
  Send-LabelJob $job
  Remove-LabelJob $job
  exit 0
}

# Orders and answers are base64 JSON, so printer names in any language survive the console.
function Write-Answer($o) { [Console]::Out.WriteLine('@@' + [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes(($o | ConvertTo-Json -Compress)))); [Console]::Out.Flush() }
$jobs = [ordered]@{}
$maxJobs = 20        # labels kept ready at once; an older one still prints, it is only drawn again
$maxAgeMinutes = 120
Write-Answer @{ ok = $true }
while ($null -ne ($line = [Console]::In.ReadLine())) {
  $sent = $false
  try {
    $o = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($line)) | ConvertFrom-Json
    foreach ($k in @($jobs.Keys)) { if (([DateTime]::UtcNow - $jobs[$k].At).TotalMinutes -gt $maxAgeMinutes) { Remove-LabelJob $jobs[$k]; $jobs.Remove($k) } }
    $wasReady = $jobs.Contains($o.key)
    if (-not $wasReady) {
      while ($jobs.Count -ge $maxJobs) { $k = @($jobs.Keys)[0]; Remove-LabelJob $jobs[$k]; $jobs.Remove($k) }
      $jobs[$o.key] = New-LabelJob $o.pdf $o.printer $o.label
    }
    if ($o.op -eq 'print') {
      $job = $jobs[$o.key]
      $jobs.Remove($o.key)
      $sent = $true
      try { Send-LabelJob $job } finally { Remove-LabelJob $job }
    }
    Write-Answer @{ ok = $true; ready = $wasReady }
  } catch { Write-Answer @{ ok = $false; sent = $sent; error = $_.Exception.GetBaseException().Message } }
}
