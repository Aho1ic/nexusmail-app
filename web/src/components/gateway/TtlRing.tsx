interface TtlRingProps {
  remainingSeconds: number | null
  isPinned: boolean
  totalSeconds?: number
  size?: number
}

export function TtlRing({
  remainingSeconds,
  isPinned,
  totalSeconds = 1800,
  size = 44,
}: TtlRingProps) {
  if (isPinned || remainingSeconds === null) {
    return (
      <div
        className="flex items-center justify-center rounded-full border border-pine/20 bg-sage/40 text-pine"
        style={{ width: size, height: size }}
        title="长期保留 (无到期时间)"
      >
        <span className="font-serif text-lg font-bold">∞</span>
      </div>
    )
  }

  const strokeWidth = 3.5
  const radius = (size - strokeWidth) / 2
  const circumference = 2 * Math.PI * radius

  const fraction = Math.min(1, Math.max(0, remainingSeconds / totalSeconds))
  const strokeDashoffset = circumference * (1 - fraction)

  const isUrgent = remainingSeconds < 300 // < 5 minutes
  const strokeColor = isUrgent ? '#dc6b4b' : '#214f3b' // coral vs pine

  const minutes = Math.floor(remainingSeconds / 60)
  const seconds = remainingSeconds % 60
  const displayTime = `${minutes}:${seconds.toString().padStart(2, '0')}`

  return (
    <div className="relative flex items-center justify-center" style={{ width: size, height: size }}>
      <svg className="h-full w-full -rotate-90" viewBox={`0 0 ${size} ${size}`}>
        <circle
          cx={size / 2}
          cy={size / 2}
          r={radius}
          fill="none"
          stroke="rgba(0,0,0,0.06)"
          strokeWidth={strokeWidth}
        />
        <circle
          cx={size / 2}
          cy={size / 2}
          r={radius}
          fill="none"
          stroke={strokeColor}
          strokeWidth={strokeWidth}
          strokeDasharray={circumference}
          strokeDashoffset={strokeDashoffset}
          strokeLinecap="round"
          className="transition-all duration-500"
        />
      </svg>
      <span
        className={`absolute font-mono text-[10px] font-bold tracking-tight ${
          isUrgent ? 'text-coral' : 'text-pine'
        }`}
      >
        {displayTime}
      </span>
    </div>
  )
}
