import { Fragment, useState } from 'react'

export const codeLength = 6

// The six digits of an authenticator app. One field lies over the boxes, so that pasting, the keyboard of a phone and a password
// manager treat it as the one number it is.
export function CodeInput({ value, onChange, label, autoFocus, large }: { value: string; onChange: (value: string) => void; label: string; autoFocus?: boolean; large?: boolean }) {
  const [focused, setFocused] = useState(false)
  const next = Math.min(value.length, codeLength - 1)
  return <div className="relative">
    <div aria-hidden className="flex items-center gap-2">
      {Array.from({ length: codeLength }, (_, at) => <Fragment key={at}>
        {at === codeLength / 2 && <span className="w-1.5" />}
        <span className={`grid min-w-0 flex-1 place-items-center rounded-2xl border bg-white font-semibold tabular-nums transition ${large ? 'h-14 text-2xl' : 'h-12 text-xl'} ${focused && at === next ? 'border-pine ring-1 ring-pine' : 'border-black/10'}`}>{value[at] ?? ''}</span>
      </Fragment>)}
    </div>
    <input aria-label={label} autoFocus={autoFocus} type="text" inputMode="numeric" autoComplete="one-time-code" value={value}
      onChange={event => onChange(event.target.value.replace(/\D/g, '').slice(0, codeLength))} onFocus={() => setFocused(true)} onBlur={() => setFocused(false)}
      className="absolute inset-0 h-full w-full cursor-text opacity-0" />
  </div>
}

// The way in without the phone.
export function RecoveryInput({ value, onChange, autoFocus }: { value: string; onChange: (value: string) => void; autoFocus?: boolean }) {
  return <input aria-label="恢复码" autoFocus={autoFocus} type="text" autoComplete="off" autoCapitalize="characters" spellCheck={false} value={value} maxLength={20}
    onChange={event => onChange(event.target.value.toUpperCase())} placeholder="XXXX-XXXX" className="input h-14 text-center text-xl font-semibold tracking-[.12em]" />
}

// codeComplete says whether there is enough to send: recovery codes are written with or without the line between.
export function codeComplete(value: string, recovery: boolean) {
  return recovery ? value.replace(/[\s-]/g, '').length === 8 : value.length === codeLength
}
