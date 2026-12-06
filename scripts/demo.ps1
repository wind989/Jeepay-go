#Requires -Version 7.0
param(
    [string]$Gateway = 'http://127.0.0.1:9216'
)

$ErrorActionPreference = 'Stop'
if (-not $env:ADMIN_TOKEN -or -not $env:MOCK_CHANNEL_TOKEN) {
    throw 'Set ADMIN_TOKEN and MOCK_CHANNEL_TOKEN to the same values used by the gateway.'
}

function Invoke-Gateway {
    param(
        [string]$Method,
        [string]$Path,
        [object]$Body,
        [string]$Token,
        [object]$App
    )

    $target = [Uri]($Gateway.TrimEnd('/') + $Path)
    $headers = @{}
    $params = @{ Uri = $target; Method = $Method; Headers = $headers; TimeoutSec = 10 }
    $bytes = [byte[]]::new(0)
    if ($null -ne $Body) {
        $json = ConvertTo-Json -InputObject $Body -Depth 8 -Compress
        $bytes = [Text.Encoding]::UTF8.GetBytes($json)
        $params.Body = $bytes
        $params.ContentType = 'application/json'
    }
    if ($Token) {
        $headers.Authorization = 'Bearer ' + $Token
    }
    if ($App) {
        $stamp = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds().ToString()
        $hash = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData($bytes)).ToLowerInvariant()
        $canonical = @('jeepay-merchant-v1', $App.appId, $stamp, $Method,
            $target.AbsolutePath, $target.Query.TrimStart('?'), $hash) -join [char]10
        $key = [Text.Encoding]::UTF8.GetBytes($App.secret)
        $signature = [Security.Cryptography.HMACSHA256]::new($key)
        try {
            $digest = $signature.ComputeHash([Text.Encoding]::UTF8.GetBytes($canonical))
        } finally {
            $signature.Dispose()
        }
        $headers['X-App-Id'] = $App.appId
        $headers['X-Timestamp'] = $stamp
        $headers['X-Signature'] = [Convert]::ToHexString($digest).ToLowerInvariant()
    }

    $response = Invoke-RestMethod @params
    if ($response.code -ne 'OK') {
        throw "Unexpected API result: $($response.code)"
    }
    return $response.data
}

$tag = [Guid]::NewGuid().ToString('N').Substring(0, 12)
$mch = Invoke-Gateway -Method POST -Path '/admin/merchants' -Token $env:ADMIN_TOKEN -Body @{
    mchNo = "M-$tag"; name = 'Demo Merchant'
}
$app = Invoke-Gateway -Method POST -Path "/admin/merchants/$($mch.mchNo)/apps" -Token $env:ADMIN_TOKEN -Body @{
    appId = "A-$tag"; name = 'Demo App'; notify = $false
}
$orderBody = @{ mchOrderNo = "O-$tag"; amount = 1099; subject = 'Demo coffee'; currency = 'CNY'; wayCode = 'MOCK_PAY' }
$order = Invoke-Gateway -Method POST -Path '/api/pay/unifiedOrder' -Body $orderBody -App $app
$retry = Invoke-Gateway -Method POST -Path '/api/pay/unifiedOrder' -Body $orderBody -App $app
if ($order.payOrderId -ne $retry.payOrderId -or $order.status -ne 'PENDING') {
    throw 'Order creation or idempotency check failed.'
}
Write-Host "Order created and retry matched. $($order.payOrderId)"

$paid = Invoke-Gateway -Method POST -Path '/channel/mock/payment' -Token $env:MOCK_CHANNEL_TOKEN -Body @{
    payOrderId = $order.payOrderId; channelOrderId = $order.channelOrderId; amount = $order.amount; currency = $order.currency
}
if ($paid.status -ne 'PAID') {
    throw 'Mock payment failed.'
}

$refund = Invoke-Gateway -Method POST -Path '/api/refund/refundOrder' -App $app -Body @{
    payOrderId = $order.payOrderId; mchRefundNo = "R-$tag"; refundAmount = $order.amount; reason = 'Demo full refund'
}
$null = Invoke-Gateway -Method POST -Path '/channel/mock/refund' -Token $env:MOCK_CHANNEL_TOKEN -Body @{
    refundOrderId = $refund.refundOrderId; refundAmount = $refund.refundAmount; succeeded = $true
}
$refundResult = Invoke-Gateway -Method GET -Path "/api/refund/query?mchRefundNo=$($refund.mchRefundNo)" -App $app
$orderResult = Invoke-Gateway -Method GET -Path "/api/pay/query?mchOrderNo=$($order.mchOrderNo)" -App $app
if ($refundResult.status -ne 'SUCCEEDED' -or $orderResult.status -ne 'REFUNDED') {
    throw 'Refund result did not match the expected final status.'
}

[pscustomobject]@{
    payOrderId = $orderResult.payOrderId
    refundOrderId = $refundResult.refundOrderId
    payment = $orderResult.status
    refund = $refundResult.status
    refundedFen = $orderResult.refundedAmount
}
